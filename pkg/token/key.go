// Copyright 2026 Stefan Prodan.
// SPDX-License-Identifier: Apache-2.0

package token

import (
	"fmt"
	"path/filepath"
	"slices"
	"sync"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"go.uber.org/zap"

	"github.com/stefanprodan/podinfo/v7/pkg/fscache"
)

// replacedKeyWindow is how long a replaced key keeps validating. A token
// valid for longer stops validating once its key has been replaced that long.
const replacedKeyWindow = time.Minute

const demoSecret = "eyJhbGciOiJIUzI1NiIsInR5cCI6IkpXVCJ9" //nolint:gosec // the demo key is public

var errNoKey = fmt.Errorf("%w: no key for the algorithm and key ID of the token", jwt.ErrTokenSignatureInvalid)

// Key holds the current signing key, HMAC or asymmetric, and the ones it
// replaced less than replacedKeyWindow ago, which still validate.
type Key struct {
	path    string
	logger  *zap.Logger
	watcher *fscache.Watcher
	now     func() time.Time

	mu       sync.Mutex
	current  *signer
	previous []replaced
}

type replaced struct {
	key   *signer
	until time.Time
}

// DemoKey returns the HMAC key built into podinfo. It is public, so its
// tokens prove nothing. A secret or a key file with the same bytes is that
// key too.
func DemoKey() *Key {
	return &Key{current: &signer{method: jwt.SigningMethodHS256, private: []byte(demoSecret), public: []byte(demoSecret), demo: true}, now: time.Now}
}

// NewStatic returns a Key for an HMAC secret that never changes.
func NewStatic(secret string) (*Key, error) {
	s, err := newHMACSigner([]byte(secret))
	if err != nil {
		return nil, err
	}
	return &Key{current: s, now: time.Now}, nil
}

// NewFromFile reads the key from the file at path and watches the file for
// changes. Content that starts with a PEM header is a private key, RSA or EC
// P-256, with nothing before or after it; content without a PEM header is the
// HMAC key, byte for byte. Close releases the watcher.
func NewFromFile(path string, logger *zap.Logger, opts ...fscache.Option) (*Key, error) {
	name := filepath.Base(path)
	watcher, err := fscache.New(filepath.Dir(path), logger, append([]fscache.Option{fscache.WithFiles(name)}, opts...)...)
	if err != nil {
		return nil, err
	}

	s, err := parseSigner(watcher.Files()[name])
	if err != nil {
		_ = watcher.Close()
		return nil, err
	}

	k := &Key{path: path, logger: logger, watcher: watcher, now: time.Now, current: s}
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

// LogFields describes the current key without its material: the mode, hmac
// or asymmetric, the algorithm, the kid of an asymmetric key and demo for
// the built-in key.
func (k *Key) LogFields() []zap.Field {
	k.mu.Lock()
	defer k.mu.Unlock()
	return k.current.logFields()
}

// demo reports whether the current key is the one built into podinfo.
func (k *Key) demo() bool {
	k.mu.Lock()
	defer k.mu.Unlock()
	return k.current.demo
}

func (k *Key) sign(claims jwt.Claims) (string, error) {
	k.mu.Lock()
	s := k.current
	k.mu.Unlock()

	token := jwt.NewWithClaims(s.method, claims)
	if s.jwk != nil {
		token.Header["kid"] = s.jwk.Kid
	}
	return token.SignedString(s.private)
}

// verification returns the jwt.Keyfunc of the Key, which leaves out the key
// built into podinfo, current or replaced, when skipDemo is set. Of the
// replaced ones still accepted, it returns those bound to the algorithm of
// the token and, when the token names one, to its kid.
func (k *Key) verification(skipDemo bool) jwt.Keyfunc {
	return func(token *jwt.Token) (any, error) {
		kid, named := token.Header["kid"]
		var keys []jwt.VerificationKey
		for _, s := range k.accepted() {
			if skipDemo && s.demo {
				continue
			}
			if s.method.Alg() == token.Method.Alg() && (!named || kid == s.kid()) {
				keys = append(keys, s.public)
			}
		}
		if len(keys) == 0 {
			return nil, errNoKey
		}
		return jwt.VerificationKeySet{Keys: keys}, nil
	}
}

func (k *Key) jwks() JWKS {
	set := JWKS{Keys: []JWK{}}
	for _, s := range k.accepted() {
		if s.jwk != nil && !slices.ContainsFunc(set.Keys, func(j JWK) bool { return j.Kid == s.jwk.Kid }) {
			set.Keys = append(set.Keys, *s.jwk)
		}
	}
	return set
}

// accepted returns the current key followed by the replaced ones that have
// not expired, the last replaced first.
func (k *Key) accepted() []*signer {
	k.mu.Lock()
	defer k.mu.Unlock()
	k.expire(k.now())
	keys := make([]*signer, 0, 1+len(k.previous))
	keys = append(keys, k.current)
	for _, r := range slices.Backward(k.previous) {
		keys = append(keys, r.key)
	}
	return keys
}

func (k *Key) expire(now time.Time) {
	k.previous = slices.DeleteFunc(k.previous, func(r replaced) bool { return !now.Before(r.until) })
}

func (k *Key) rotate(content []byte) {
	s, err := parseSigner(content)
	if err != nil {
		k.logger.Error("reloading the JWT signing key failed, keeping the current one", zap.String("path", k.path), zap.Error(err))
		return
	}

	k.mu.Lock()
	if s.equal(k.current) {
		k.mu.Unlock()
		return
	}
	now := k.now()
	k.expire(now)
	k.previous = append(k.previous, replaced{key: k.current, until: now.Add(replacedKeyWindow)})
	k.current = s
	k.mu.Unlock()
	k.logger.Info("reloaded the JWT signing key", append([]zap.Field{zap.String("path", k.path)}, s.logFields()...)...)
}
