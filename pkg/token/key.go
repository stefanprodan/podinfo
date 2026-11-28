// Copyright 2026 Stefan Prodan.
// SPDX-License-Identifier: Apache-2.0

package token

import (
	"bytes"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"sync"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"go.uber.org/zap"

	"github.com/stefanprodan/podinfo/pkg/fscache"
)

// replacedKeyWindow is how long a replaced key keeps validating. A token
// valid for longer stops validating once its key has been replaced that long.
const replacedKeyWindow = time.Minute

// MinKeyLength is the shortest HMAC key accepted, in bytes: the size of the
// HS256 hash, as RFC 7518 requires.
const MinKeyLength = 32

const demoSecret = "eyJhbGciOiJIUzI1NiIsInR5cCI6IkpXVCJ9" //nolint:gosec // the demo key is public

var errEmpty = errors.New("the key file is empty or not a regular file")

// Key holds the current HMAC key, which signs, and the ones it replaced less
// than replacedKeyWindow ago, which still validate.
type Key struct {
	path    string
	logger  *zap.Logger
	watcher *fscache.Watcher
	now     func() time.Time

	mu       sync.Mutex
	current  []byte
	previous []replaced
}

type replaced struct {
	key   []byte
	until time.Time
}

// DemoKey returns the key built into podinfo. It is public, so its tokens
// prove nothing.
func DemoKey() *Key {
	return &Key{current: []byte(demoSecret), now: time.Now}
}

// NewStatic returns a Key for a secret that never changes.
func NewStatic(secret string) (*Key, error) {
	if err := checkLength([]byte(secret)); err != nil {
		return nil, err
	}
	return &Key{current: []byte(secret), now: time.Now}, nil
}

// NewFromFile reads the key from the file at path, byte for byte, and watches
// the file for changes. Close releases the watcher.
func NewFromFile(path string, logger *zap.Logger, opts ...fscache.Option) (*Key, error) {
	name := filepath.Base(path)
	watcher, err := fscache.New(filepath.Dir(path), logger, append([]fscache.Option{fscache.WithFiles(name)}, opts...)...)
	if err != nil {
		return nil, err
	}

	secret := watcher.Files()[name]
	if err := checkFile(secret); err != nil {
		_ = watcher.Close()
		return nil, err
	}

	k := &Key{path: path, logger: logger, watcher: watcher, now: time.Now, current: secret}
	watcher.Subscribe(func(files map[string][]byte) { k.rotate(files[name]) })
	watcher.Start()
	return k, nil
}

// Close stops watching the key file.
func (k *Key) Close() error {
	if k.watcher == nil {
		return nil
	}
	return k.watcher.Close()
}

func checkLength(secret []byte) error {
	if len(secret) < MinKeyLength {
		return fmt.Errorf("the HMAC key is %d bytes, the minimum is %d", len(secret), MinKeyLength)
	}
	return nil
}

func checkFile(secret []byte) error {
	if len(secret) == 0 {
		return errEmpty
	}
	return checkLength(secret)
}

func (k *Key) signing() []byte {
	k.mu.Lock()
	defer k.mu.Unlock()
	return k.current
}

// verification is the jwt.Keyfunc of the Key: the current key, then the
// replaced ones still accepted.
func (k *Key) verification(*jwt.Token) (any, error) {
	k.mu.Lock()
	defer k.mu.Unlock()
	now := k.now()
	k.previous = slices.DeleteFunc(k.previous, func(r replaced) bool { return !now.Before(r.until) })
	keys := make([]jwt.VerificationKey, 0, 1+len(k.previous))
	keys = append(keys, k.current)
	for _, r := range k.previous {
		keys = append(keys, r.key)
	}
	return jwt.VerificationKeySet{Keys: keys}, nil
}

func (k *Key) rotate(secret []byte) {
	if err := checkFile(secret); err != nil {
		k.logger.Error("reloading the JWT signing key failed, keeping the current one", zap.String("path", k.path), zap.Error(err))
		return
	}

	k.mu.Lock()
	if bytes.Equal(secret, k.current) {
		k.mu.Unlock()
		return
	}
	now := k.now()
	k.previous = slices.DeleteFunc(k.previous, func(r replaced) bool { return !now.Before(r.until) })
	k.previous = append(k.previous, replaced{key: k.current, until: now.Add(replacedKeyWindow)})
	k.current = secret
	k.mu.Unlock()
	k.logger.Info("reloaded the JWT signing key", zap.String("path", k.path))
}
