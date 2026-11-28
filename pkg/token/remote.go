// Copyright 2026 Stefan Prodan.
// SPDX-License-Identifier: Apache-2.0

package token

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rsa"
	"crypto/tls"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"math/big"
	"net"
	"net/http"
	"net/url"
	"slices"
	"sync"
	"time"

	"github.com/golang-jwt/jwt/v5"
	"go.uber.org/zap"
)

const (
	// DefaultJWKSRefresh is the default of --jwt-jwks-refresh, the interval
	// between two fetches of a remote JWKS.
	DefaultJWKSRefresh = 5 * time.Minute

	// MinJWKSRefresh is the shortest interval NewRemoteKeys accepts.
	MinJWKSRefresh = 10 * time.Second

	jwksTimeout = 10 * time.Second
	jwksMaxSize = 1 << 20
	jwksMaxKeys = 100

	// maxKidLength is the longest kid of a remote key, in bytes.
	maxKidLength = 256

	// maxRSAKeyBits bounds the cost of verifying with a remote key.
	maxRSAKeyBits = 8192

	// kidRefreshInterval is the shortest time between the end of a fetch and
	// one made because a token names a kid that is not in the set.
	kidRefreshInterval = 10 * time.Second

	// kidRefreshWait is how long the validation of such a token waits for
	// the fetch.
	kidRefreshWait = 3 * time.Second

	// maxKidWaiters is how many validations wait for a fetch at a time.
	maxKidWaiters = 64
)

// remoteKey is a public key of a remote JWKS and the algorithm it is bound
// to. named tells a key with an empty kid from one without a kid.
type remoteKey struct {
	kid        string
	named      bool
	alg        string
	public     any
	thumbprint string
}

// RemoteKeys is the set of public keys published at a JWKS URL, fetched in
// the background. Of the keys in the set it holds the RSA ones of 2048 to
// 8192 bits and the EC P-256 ones that are not marked for another use,
// operation or algorithm than verifying RS256 and ES256 signatures.
type RemoteKeys struct {
	url string
	// logURL is the URL without its user, password and query.
	logURL string
	logger *zap.Logger
	client *http.Client
	now    func() time.Time
	// after is time.After outside the tests.
	after func(time.Duration) <-chan time.Time
	// wait is how long the validation of a token with an unknown kid waits
	// for a fetch.
	wait    time.Duration
	cancel  context.CancelFunc
	stopped chan struct{}
	// kick asks the refresher for a fetch before the next tick.
	kick chan struct{}

	mu     sync.Mutex
	keys   []remoteKey
	loaded bool
	// fetching is closed when the fetch that is running or asked for ends,
	// and nil between fetches.
	fetching chan struct{}
	// lastFetch is when the last fetch ended and failed whether it ended
	// with an error.
	lastFetch time.Time
	failed    bool
	// waiters counts the validations waiting for a fetch.
	waiters int
	closed  bool
}

// NewRemoteKeys returns the keys of the JWKS at rawURL, an http or https
// URL. The first fetch starts at once and does not block: the set is empty
// until a fetch succeeds, which is tried every ten seconds until one does,
// and a failed fetch keeps the keys of the last good one. The set is then
// fetched again every refresh, which must be MinJWKSRefresh or more, and
// when a token names a kid that is not in it, ten seconds after the last
// fetch at the earliest. Redirects are not followed. Close stops the
// fetches.
func NewRemoteKeys(rawURL string, refresh time.Duration, logger *zap.Logger) (*RemoteKeys, error) {
	if refresh < MinJWKSRefresh {
		return nil, fmt.Errorf("the JWKS refresh interval %s is shorter than %s", refresh, MinJWKSRefresh)
	}
	r, err := newRemoteKeys(rawURL, logger)
	if err != nil {
		return nil, err
	}
	ticker := time.NewTicker(refresh)
	r.start(ticker.C, ticker.Stop)
	return r, nil
}

// newRemoteKeys returns a set that fetches nothing until start is called.
// Its errors leave out the URL, which can hold credentials.
func newRemoteKeys(rawURL string, logger *zap.Logger) (*RemoteKeys, error) {
	u, err := url.Parse(rawURL)
	if err != nil {
		return nil, errors.New("the JWKS URL cannot be parsed")
	}
	if (u.Scheme != "http" && u.Scheme != "https") || u.Hostname() == "" {
		return nil, errors.New("the JWKS URL is not an http or https URL with a host")
	}

	return &RemoteKeys{
		url:    rawURL,
		logURL: (&url.URL{Scheme: u.Scheme, Host: u.Host, Path: u.Path}).String(),
		logger: logger,
		client: &http.Client{
			Timeout: jwksTimeout,
			// The fetches are too far apart to reuse a connection.
			Transport: &http.Transport{Proxy: http.ProxyFromEnvironment, DisableKeepAlives: true},
			// The keys of the host a redirect points to are not trusted.
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		},
		now:      time.Now,
		after:    time.After,
		wait:     kidRefreshWait,
		stopped:  make(chan struct{}),
		kick:     make(chan struct{}, 1),
		fetching: make(chan struct{}),
	}, nil
}

// start fetches the set, then again at every tick. stop releases the source
// of the ticks when Close ends the fetches.
func (r *RemoteKeys) start(tick <-chan time.Time, stop func()) {
	ctx, cancel := context.WithCancel(context.Background())
	r.cancel = cancel
	go func() {
		defer close(r.stopped)
		defer stop()
		r.run(ctx, tick)
	}()
}

// Close stops fetching the set and waits for a fetch in progress to end.
// The keys already fetched keep validating. It does nothing on a nil set.
func (r *RemoteKeys) Close() {
	if r == nil {
		return
	}
	r.cancel()
	<-r.stopped
}

func (r *RemoteKeys) run(ctx context.Context, tick <-chan time.Time) {
	for {
		r.fetch(ctx)

		// Until the set has loaded once, the fetch is tried again without
		// waiting for a tick. Counting from the end of every fetch keeps
		// the retries kidRefreshInterval away from a fetch for a kid.
		var retry <-chan time.Time
		r.mu.Lock()
		loaded := r.loaded
		r.mu.Unlock()
		if !loaded {
			retry = r.after(kidRefreshInterval)
		}

		select {
		case <-ctx.Done():
			r.mu.Lock()
			r.closed = true
			if r.fetching != nil {
				close(r.fetching)
				r.fetching = nil
			}
			r.mu.Unlock()
			return
		case <-tick:
		case <-retry:
		case <-r.kick:
		}
	}
}

func (r *RemoteKeys) fetch(ctx context.Context) {
	r.mu.Lock()
	if r.fetching == nil {
		r.fetching = make(chan struct{})
	}
	r.mu.Unlock()

	keys, err := r.get(ctx)
	switch {
	case err == nil:
		r.store(keys)
	case ctx.Err() == nil:
		r.logger.Warn("fetching the remote JWKS failed, keeping the current keys", zap.String("url", r.logURL), zap.Error(err))
	}

	r.mu.Lock()
	done := r.fetching
	r.fetching = nil
	r.lastFetch, r.failed = r.now(), err != nil
	// A fetch asked for while this one was running has been served by it.
	select {
	case <-r.kick:
	default:
	}
	r.mu.Unlock()
	close(done)
}

func (r *RemoteKeys) store(keys []remoteKey) {
	ids := func(keys []remoteKey) []string {
		out := make([]string, 0, len(keys))
		for _, k := range keys {
			out = append(out, fmt.Sprintf("%t %s %s", k.named, k.kid, k.thumbprint))
		}
		slices.Sort(out)
		return out
	}

	r.mu.Lock()
	changed := !r.loaded || !slices.Equal(ids(r.keys), ids(keys))
	r.keys, r.loaded = keys, true
	r.mu.Unlock()
	if !changed {
		return
	}

	kids := make([]string, 0, len(keys))
	for _, k := range keys {
		kids = append(kids, k.kid)
	}
	r.logger.Info("loaded the remote JWKS", zap.String("url", r.logURL), zap.Strings("kids", kids))
}

// get fetches the set and returns the keys it can use. A key it cannot use
// is left out, a response it cannot read is an error.
func (r *RemoteKeys) get(ctx context.Context) ([]remoteKey, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, r.url, http.NoBody)
	if err != nil {
		return nil, errors.New("the request cannot be built")
	}
	req.Header.Set("Accept", "application/json")
	resp, err := r.client.Do(req)
	if err != nil {
		return nil, requestFailure(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("the response status is %d", resp.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, jwksMaxSize+1))
	if err != nil {
		return nil, requestFailure(err)
	}
	if len(body) > jwksMaxSize {
		return nil, fmt.Errorf("the response is larger than %d bytes", jwksMaxSize)
	}

	// The members are looked up by their exact names: decoding into a
	// struct would match them without regard to case.
	var set map[string]json.RawMessage
	if err := json.Unmarshal(body, &set); err != nil {
		return nil, fmt.Errorf("decoding the key set failed: %w", err)
	}
	var raws []json.RawMessage
	if raw, ok := set["keys"]; ok {
		if err := json.Unmarshal(raw, &raws); err != nil {
			return nil, fmt.Errorf("decoding the key set failed: %w", err)
		}
	}
	if raws == nil {
		return nil, errors.New("the response has no keys array")
	}
	if len(raws) > jwksMaxKeys {
		return nil, fmt.Errorf("the key set has %d keys, the maximum is %d", len(raws), jwksMaxKeys)
	}

	keys := make([]remoteKey, 0, len(raws))
	for _, raw := range raws {
		key, err := parseRemoteKey(raw)
		if err != nil {
			kid := key.kid[:min(len(key.kid), maxKidLength)]
			r.logger.Debug("skipping a key of the remote JWKS", zap.String("url", r.logURL), zap.String("kid", kid), zap.Error(err))
			continue
		}
		keys = append(keys, key)
	}
	return keys, nil
}

// requestFailure describes why a request failed without the text of err,
// unless err is of a kind that cannot quote the URL or the Location header
// of a redirect, either of which can hold credentials.
func requestFailure(err error) error {
	if netErr, ok := errors.AsType[net.Error](err); ok && netErr.Timeout() {
		return errors.New("the request timed out")
	}
	if opErr, ok := errors.AsType[*net.OpError](err); ok {
		return opErr
	}
	if certErr, ok := errors.AsType[*tls.CertificateVerificationError](err); ok {
		return fmt.Errorf("the server certificate is not valid: %w", certErr.Err)
	}
	return errors.New("the request failed")
}

// parseRemoteKey returns the public key of a JWK that can verify RS256 or
// ES256 signatures. A member that is present must have its JSON type and a
// permitted value: an empty or null use, alg or key_ops is not an absent
// one. Only the public members are read, so a symmetric key is refused and
// a private key is used as its public half. With an error the key has
// nothing but the kid, when the JWK has a valid one.
func parseRemoteKey(raw json.RawMessage) (remoteKey, error) {
	var members map[string]json.RawMessage
	if err := json.Unmarshal(raw, &members); err != nil {
		return remoteKey{}, errors.New("the key is not a JSON object")
	}
	member := func(name string) (value string, present bool, err error) {
		data, present := members[name]
		if !present {
			return "", false, nil
		}
		var decoded any
		if err := json.Unmarshal(data, &decoded); err != nil {
			return "", true, err
		}
		value, ok := decoded.(string)
		if !ok {
			return "", true, fmt.Errorf("the member %s is not a string", name)
		}
		return value, true, nil
	}

	kid, named, err := member("kid")
	if err != nil {
		return remoteKey{}, err
	}
	skipped := remoteKey{kid: kid[:min(len(kid), maxKidLength)]}
	if len(kid) > maxKidLength {
		return skipped, fmt.Errorf("the kid is %d bytes, the maximum is %d", len(kid), maxKidLength)
	}
	if use, present, err := member("use"); err != nil {
		return skipped, err
	} else if present && use != "sig" {
		return skipped, fmt.Errorf("the key use is %q", use)
	}
	if data, present := members["key_ops"]; present {
		var ops []string
		if err := json.Unmarshal(data, &ops); err != nil || ops == nil {
			return skipped, errors.New("the member key_ops is not an array of strings")
		}
		if !slices.Contains(ops, "verify") {
			return skipped, errors.New("the key operations do not include verify")
		}
	}

	values := make(map[string]string, len(members))
	for _, name := range []string{"kty", "n", "e", "crv", "x", "y"} {
		if values[name], _, err = member(name); err != nil {
			return skipped, err
		}
	}
	key := remoteKey{kid: kid, named: named}
	switch values["kty"] {
	case "RSA":
		key.alg = jwt.SigningMethodRS256.Alg()
		key.public, key.thumbprint, err = rsaPublicKey(values["n"], values["e"])
	case "EC":
		key.alg = jwt.SigningMethodES256.Alg()
		key.public, key.thumbprint, err = ecPublicKey(values["crv"], values["x"], values["y"])
	default:
		err = fmt.Errorf("the key type %q is not supported", values["kty"])
	}
	if err != nil {
		return skipped, err
	}

	if declared, present, err := member("alg"); err != nil {
		return skipped, err
	} else if present && declared != key.alg {
		return skipped, fmt.Errorf("the key algorithm is %q, want %s", declared, key.alg)
	}
	return key, nil
}

// rsaPublicKey returns the RSA key of the n and e members of a JWK and its
// RFC 7638 thumbprint.
func rsaPublicKey(modulus, exponent string) (*rsa.PublicKey, string, error) {
	n, err := base64.RawURLEncoding.DecodeString(modulus)
	if err != nil {
		return nil, "", fmt.Errorf("decoding the RSA modulus failed: %w", err)
	}
	rawE, err := base64.RawURLEncoding.DecodeString(exponent)
	if err != nil {
		return nil, "", fmt.Errorf("decoding the RSA exponent failed: %w", err)
	}
	key := &rsa.PublicKey{N: new(big.Int).SetBytes(n)}
	if bits := key.N.BitLen(); bits < minRSAKeyBits || bits > maxRSAKeyBits {
		return nil, "", fmt.Errorf("the RSA key is %d bits, outside %d to %d", bits, minRSAKeyBits, maxRSAKeyBits)
	}
	e := new(big.Int).SetBytes(rawE)
	if !e.IsInt64() || e.Int64() < 3 || e.Int64() > math.MaxInt32 || e.Bit(0) == 0 {
		return nil, "", errors.New("the RSA exponent is not valid")
	}
	key.E = int(e.Int64())
	return key, rsaJWK(key).Kid, nil
}

// ecPublicKey returns the P-256 key of the crv, x and y members of a JWK and
// its RFC 7638 thumbprint.
func ecPublicKey(curve, rawX, rawY string) (*ecdsa.PublicKey, string, error) {
	if curve != "P-256" {
		return nil, "", fmt.Errorf("the EC key is on curve %q, only P-256 is supported", curve)
	}
	x, err := base64.RawURLEncoding.DecodeString(rawX)
	if err != nil {
		return nil, "", fmt.Errorf("decoding the EC x coordinate failed: %w", err)
	}
	y, err := base64.RawURLEncoding.DecodeString(rawY)
	if err != nil {
		return nil, "", fmt.Errorf("decoding the EC y coordinate failed: %w", err)
	}
	const size = 32
	if len(x) != size || len(y) != size {
		return nil, "", fmt.Errorf("the EC coordinates are not %d bytes each", size)
	}
	key, err := ecdsa.ParseUncompressedPublicKey(elliptic.P256(), slices.Concat([]byte{4}, x, y))
	if err != nil {
		return nil, "", err
	}
	jwk, err := ecJWK(key)
	if err != nil {
		return nil, "", err
	}
	return key, jwk.Kid, nil
}

// verification returns the jwt.Keyfunc of the set: the keys bound to the
// algorithm of the token and, when the token names a kid, the ones that
// have that kid. A kid that no key has makes it fetch the set, see
// refreshFor; a kid that no key can have does not.
func (r *RemoteKeys) verification(ctx context.Context) jwt.Keyfunc {
	return func(token *jwt.Token) (any, error) {
		alg := token.Method.Alg()
		if alg != jwt.SigningMethodRS256.Alg() && alg != jwt.SigningMethodES256.Alg() {
			return nil, errNoKey
		}
		header, named := token.Header["kid"]
		kid, isString := header.(string)
		if named && (!isString || len(kid) > maxKidLength) {
			return nil, errNoKey
		}
		keys, known := r.match(alg, kid, named)
		if named && !known {
			r.refreshFor(ctx)
			keys, _ = r.match(alg, kid, named)
		}
		if len(keys) == 0 {
			return nil, errNoKey
		}
		return jwt.VerificationKeySet{Keys: keys}, nil
	}
}

// match returns the keys for a token and whether a key of any algorithm has
// its kid. A token that names a kid, even an empty one, is matched to the
// keys that have that kid, and a token without one to every key.
func (r *RemoteKeys) match(alg, kid string, named bool) (keys []jwt.VerificationKey, known bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, k := range r.keys {
		if named && (!k.named || kid != k.kid) {
			continue
		}
		known = true
		if k.alg == alg {
			keys = append(keys, k.public)
		}
	}
	return keys, known
}

// refreshFor asks for a fetch when none is running, ctx has not ended and
// the last fetch ended kidRefreshInterval ago or more, then waits for the
// running fetch until it ends, ctx ends or the wait is over; the fetch goes
// on. It does not wait when the last fetch failed, so that a server that
// does not answer delays the callers once and not at every attempt, nor
// when maxKidWaiters callers are waiting already.
func (r *RemoteKeys) refreshFor(ctx context.Context) {
	r.mu.Lock()
	done := r.fetching
	if done == nil && ctx.Err() == nil && !r.closed && r.now().Sub(r.lastFetch) >= kidRefreshInterval {
		done = make(chan struct{})
		r.fetching = done
		r.kick <- struct{}{}
	}
	if done == nil || r.failed || r.waiters >= maxKidWaiters {
		r.mu.Unlock()
		return
	}
	r.waiters++
	r.mu.Unlock()
	defer func() {
		r.mu.Lock()
		r.waiters--
		r.mu.Unlock()
	}()

	timer := time.NewTimer(r.wait)
	defer timer.Stop()
	select {
	case <-done:
	case <-ctx.Done():
	case <-timer.C:
	}
}
