// Copyright 2026 Stefan Prodan.
// SPDX-License-Identifier: Apache-2.0

package jwtkey

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v4"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"

	"github.com/stefanprodan/podinfo/pkg/fscache"
)

type clock struct{ t time.Time }

func (c *clock) now() time.Time { return c.t }

func newKey(secret string, c *clock) (*Key, *observer.ObservedLogs) {
	core, logs := observer.New(zap.InfoLevel)
	k := NewStatic(secret)
	k.logger = zap.New(core)
	k.now = c.now
	return k, logs
}

func sign(t *testing.T, k *Key) string {
	t.Helper()
	token, err := k.Sign(jwt.RegisteredClaims{ExpiresAt: jwt.NewNumericDate(time.Now().Add(time.Hour))})
	if err != nil {
		t.Fatal(err)
	}
	return token
}

func parse(k *Key, token string) error {
	_, err := k.Parse(token, &jwt.RegisteredClaims{})
	return err
}

func writeFile(t *testing.T, name, data string) {
	t.Helper()
	if err := os.WriteFile(name, []byte(data), 0o600); err != nil {
		t.Fatal(err)
	}
}

func eventually(t *testing.T, msg string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(30 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatal(msg)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func TestStatic(t *testing.T) {
	k := NewStatic("secret")
	token := sign(t, k)

	if err := parse(k, token); err != nil {
		t.Errorf("got %v for a token signed with the key", err)
	}
	if err := parse(NewStatic("secret"), token); err != nil {
		t.Errorf("got %v from another holder of the same secret", err)
	}
	if err := parse(NewStatic("other"), token); !errors.Is(err, jwt.ErrSignatureInvalid) {
		t.Errorf("got %v for a token signed with another secret, want %v", err, jwt.ErrSignatureInvalid)
	}
	if err := k.Close(); err != nil {
		t.Errorf("Close returned %v", err)
	}
}

func TestParseRejectsOtherMethods(t *testing.T) {
	token, err := jwt.NewWithClaims(jwt.SigningMethodNone, jwt.RegisteredClaims{}).SignedString(jwt.UnsafeAllowNoneSignatureType)
	if err != nil {
		t.Fatal(err)
	}
	if err := parse(NewStatic("secret"), token); err == nil {
		t.Error("expected an error for an unsigned token")
	}
}

func TestRotation(t *testing.T) {
	c := &clock{t: time.Date(2026, 11, 28, 10, 0, 0, 0, time.UTC)}
	k, logs := newKey("first", c)
	first := sign(t, k)

	k.rotate([]byte("second"))
	second := sign(t, k)
	if err := parse(NewStatic("second"), second); err != nil {
		t.Fatalf("got %v, want a token signed with the new key", err)
	}
	if n := logs.FilterMessage("reloaded the JWT signing key").Len(); n != 1 {
		t.Errorf("got %d reload logs, want 1", n)
	}

	c.t = c.t.Add(TokenLifetime - time.Second)
	if err := parse(k, first); err != nil {
		t.Errorf("got %v for the previous key within the token lifetime", err)
	}

	c.t = c.t.Add(time.Second)
	if err := parse(k, first); !errors.Is(err, jwt.ErrSignatureInvalid) {
		t.Errorf("got %v for the previous key after the token lifetime, want %v", err, jwt.ErrSignatureInvalid)
	}
	if err := parse(k, second); err != nil {
		t.Errorf("got %v for the current key", err)
	}
}

func TestRotationTwice(t *testing.T) {
	c := &clock{t: time.Date(2026, 11, 28, 10, 0, 0, 0, time.UTC)}
	k, _ := newKey("first", c)
	first := sign(t, k)
	k.rotate([]byte("second"))
	second := sign(t, k)
	c.t = c.t.Add(TokenLifetime / 2)
	k.rotate([]byte("third"))

	if err := parse(k, first); err != nil {
		t.Errorf("got %v for the first key within the token lifetime", err)
	}

	c.t = c.t.Add(TokenLifetime / 2)
	if err := parse(k, first); !errors.Is(err, jwt.ErrSignatureInvalid) {
		t.Errorf("got %v for the first key after the token lifetime, want %v", err, jwt.ErrSignatureInvalid)
	}
	if err := parse(k, second); err != nil {
		t.Errorf("got %v for the second key within the token lifetime", err)
	}

	c.t = c.t.Add(TokenLifetime / 2)
	if err := parse(k, second); !errors.Is(err, jwt.ErrSignatureInvalid) {
		t.Errorf("got %v for the second key after the token lifetime, want %v", err, jwt.ErrSignatureInvalid)
	}
}

func TestRotationUnchanged(t *testing.T) {
	c := &clock{t: time.Date(2026, 11, 28, 10, 0, 0, 0, time.UTC)}
	k, logs := newKey("first", c)
	first := sign(t, k)
	k.rotate([]byte("second"))

	c.t = c.t.Add(TokenLifetime - time.Second)
	k.rotate([]byte("second"))
	c.t = c.t.Add(time.Second)

	if err := parse(k, first); err == nil {
		t.Error("an unchanged reload extended the previous key")
	}
	if n := logs.FilterMessage("reloaded the JWT signing key").Len(); n != 1 {
		t.Errorf("got %d reload logs, want 1", n)
	}
}

func TestRotationEmpty(t *testing.T) {
	k, logs := newKey("first", &clock{})
	token := sign(t, k)

	k.rotate(nil)

	if err := parse(k, token); err != nil {
		t.Errorf("got %v after an empty reload, want the key kept", err)
	}
	if err := parse(NewStatic("first"), sign(t, k)); err != nil {
		t.Errorf("got %v, want new tokens signed with the kept key", err)
	}
	if n := logs.FilterLevelExact(zap.ErrorLevel).Len(); n != 1 {
		t.Errorf("got %d error logs, want 1", n)
	}
}

func TestLogsOmitKey(t *testing.T) {
	k, logs := newKey("first-secret", &clock{})
	k.rotate([]byte("second-secret"))
	k.rotate(nil)

	if logs.Len() != 2 {
		t.Fatalf("got %d logs, want 2", logs.Len())
	}
	for _, entry := range logs.All() {
		if line := fmt.Sprint(entry.Message, entry.ContextMap()); strings.Contains(line, "secret") {
			t.Errorf("log contains the key: %s", line)
		}
	}
}

func TestFromFile(t *testing.T) {
	file := filepath.Join(t.TempDir(), "jwt-secret")
	writeFile(t, file, "first\n")
	core, logs := observer.New(zap.InfoLevel)
	k, err := NewFromFile(file, zap.New(core), fscache.WithDebounce(20*time.Millisecond), fscache.WithResync(time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = k.Close() })

	first := sign(t, k)
	if err := parse(NewStatic("first\n"), first); err != nil {
		t.Fatalf("got %v, want the file content as the key, byte for byte", err)
	}

	writeFile(t, file, "second")
	eventually(t, "the rewritten key was not loaded", func() bool { return parse(NewStatic("second"), sign(t, k)) == nil })
	if err := parse(k, first); err != nil {
		t.Errorf("got %v for a token issued before the rotation", err)
	}

	writeFile(t, file, "")
	eventually(t, "the empty file was not reported", func() bool { return logs.FilterLevelExact(zap.ErrorLevel).Len() > 0 })
	if err := parse(NewStatic("second"), sign(t, k)); err != nil {
		t.Errorf("got %v after an empty reload, want the key kept", err)
	}
}

func TestFromFileSymlinkSwap(t *testing.T) {
	dir := t.TempDir()
	for v, secret := range map[string]string{"..v1": "first", "..v2": "second"} {
		if err := os.Mkdir(filepath.Join(dir, v), 0o700); err != nil {
			t.Fatal(err)
		}
		writeFile(t, filepath.Join(dir, v, "jwt-secret"), secret)
	}
	data := filepath.Join(dir, "..data")
	if err := os.Symlink("..v1", data); err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(dir, "jwt-secret")
	if err := os.Symlink(filepath.Join("..data", "jwt-secret"), file); err != nil {
		t.Fatal(err)
	}
	k, err := NewFromFile(file, zap.NewNop(), fscache.WithDebounce(20*time.Millisecond), fscache.WithResync(time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = k.Close() })

	tmp := filepath.Join(dir, "..data_tmp")
	if err := os.Symlink("..v2", tmp); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(tmp, data); err != nil {
		t.Fatal(err)
	}
	if err := os.RemoveAll(filepath.Join(dir, "..v1")); err != nil {
		t.Fatal(err)
	}
	eventually(t, "the ..data swap was not picked up", func() bool { return parse(NewStatic("second"), sign(t, k)) == nil })
}

func TestFromFileInvalid(t *testing.T) {
	dir := t.TempDir()
	if _, err := NewFromFile(filepath.Join(dir, "missing"), zap.NewNop()); err == nil {
		t.Error("expected an error for a missing file")
	}

	empty := filepath.Join(dir, "empty")
	writeFile(t, empty, "")
	if _, err := NewFromFile(empty, zap.NewNop()); err == nil {
		t.Error("expected an error for an empty file")
	}

	if _, err := NewFromFile(dir, zap.NewNop()); err == nil {
		t.Error("expected an error for a directory")
	}

	unreadable := filepath.Join(dir, "unreadable")
	writeFile(t, unreadable, "secret")
	if err := os.Chmod(unreadable, 0); err != nil {
		t.Fatal(err)
	}
	if os.Geteuid() != 0 {
		if _, err := NewFromFile(unreadable, zap.NewNop()); err == nil {
			t.Error("expected an error for an unreadable file")
		}
	}
}
