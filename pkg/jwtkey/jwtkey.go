// Copyright 2026 Stefan Prodan.
// SPDX-License-Identifier: Apache-2.0

package jwtkey

import (
	"bytes"
	"errors"
	"path/filepath"
	"slices"
	"sync"
	"time"

	"github.com/golang-jwt/jwt/v4"
	"go.uber.org/zap"

	"github.com/stefanprodan/podinfo/pkg/fscache"
)

// TokenLifetime is how long an issued token is valid, and how long a replaced
// key keeps validating.
const TokenLifetime = time.Minute

var errEmpty = errors.New("the key file is empty or not a regular file")

// Key signs tokens with the current HMAC key and validates them with the
// current key or one it replaced less than TokenLifetime ago.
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

// NewStatic returns a Key for a secret that never changes.
func NewStatic(secret string) *Key {
	return &Key{current: []byte(secret), now: time.Now}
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
	if len(secret) == 0 {
		_ = watcher.Close()
		return nil, errEmpty
	}

	k := &Key{path: path, logger: logger, watcher: watcher, now: time.Now, current: secret}
	watcher.Subscribe(func(files map[string][]byte) { k.rotate(files[name]) })
	watcher.Start()
	return k, nil
}

// Sign returns claims as an HS256 token signed with the current key.
func (k *Key) Sign(claims jwt.Claims) (string, error) {
	return jwt.NewWithClaims(jwt.SigningMethodHS256, claims).SignedString(k.keys()[0])
}

// Parse decodes token into claims and validates its registered claims and its
// HMAC signature, against the current key and then the replaced ones.
func (k *Key) Parse(token string, claims jwt.Claims) (*jwt.Token, error) {
	var parsed *jwt.Token
	var err error
	for _, key := range k.keys() {
		parsed, err = jwt.ParseWithClaims(token, claims, func(t *jwt.Token) (any, error) {
			if _, ok := t.Method.(*jwt.SigningMethodHMAC); !ok {
				return nil, errors.New("invalid signing method")
			}
			return key, nil
		})
		if !errors.Is(err, jwt.ErrSignatureInvalid) {
			break
		}
	}
	return parsed, err
}

// Close stops watching the key file.
func (k *Key) Close() error {
	if k.watcher == nil {
		return nil
	}
	return k.watcher.Close()
}

func (k *Key) keys() [][]byte {
	k.mu.Lock()
	defer k.mu.Unlock()
	now := k.now()
	k.previous = slices.DeleteFunc(k.previous, func(r replaced) bool { return !now.Before(r.until) })
	keys := make([][]byte, 0, 1+len(k.previous))
	keys = append(keys, k.current)
	for _, r := range k.previous {
		keys = append(keys, r.key)
	}
	return keys
}

func (k *Key) rotate(secret []byte) {
	if len(secret) == 0 {
		k.logger.Error("reloading the JWT signing key failed, keeping the current one", zap.String("path", k.path), zap.Error(errEmpty))
		return
	}

	k.mu.Lock()
	if bytes.Equal(secret, k.current) {
		k.mu.Unlock()
		return
	}
	k.previous = append(k.previous, replaced{key: k.current, until: k.now().Add(TokenLifetime)})
	k.current = secret
	k.mu.Unlock()
	k.logger.Info("reloaded the JWT signing key", zap.String("path", k.path))
}
