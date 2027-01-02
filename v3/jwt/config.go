package jwtware

import (
	"context"
	"crypto/ecdsa"
	"crypto/rsa"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/MicahParks/keyfunc/v2"
	"github.com/gofiber/fiber/v3"
	"github.com/gofiber/fiber/v3/extractors"
	"github.com/golang-jwt/jwt/v5"
)

var (
	// ErrJWTAlg is returned when the JWT header did not contain the expected algorithm.
	ErrJWTAlg = errors.New("the JWT header did not contain the expected algorithm")

	// ErrMissingToken is returned when no JWT token is found in the request.
	ErrMissingToken = errors.New("missing or malformed JWT")
)

// Config defines the config for JWT middleware
type Config struct {
	// Next defines a function to skip this middleware when returned true.
	// The response is still marked private if the URL carries a token.
	//
	// Optional. Default: nil
	Next func(fiber.Ctx) bool

	// SuccessHandler is executed when a token is successfully validated.
	// Optional. Default: nil
	SuccessHandler fiber.Handler

	// ErrorHandler is executed when token validation fails.
	// It allows customization of JWT error responses.
	// Optional. Default: 401 Invalid or expired JWT
	ErrorHandler fiber.ErrorHandler

	// Realm names the protected area in the "WWW-Authenticate" challenge that
	// RFC 9110 Section 15.5.2 and RFC 6750 Section 3 require on a rejected
	// request. The challenge is only added when the response does not already
	// carry one, so an ErrorHandler may write its own instead.
	//
	// Optional. Default: "Restricted"
	Realm string

	// SigningKey is the primary key used to validate tokens.
	// Used as a fallback if SigningKeys is empty.
	// At least one of the following is required: KeyFunc, JWKSetURLs, SigningKeys, or SigningKey.
	SigningKey SigningKey

	// SigningKeys is a map of keys used to validate tokens with the "kid" field.
	// A "kid" found here wins over the same "kid" published by JWKSetURLs.
	// At least one of the following is required: KeyFunc, JWKSetURLs, SigningKeys, or SigningKey.
	SigningKeys map[string]SigningKey

	// Claims are extendable claims data defining token content.
	// Optional. Default value jwt.MapClaims
	Claims jwt.Claims

	// Extractor defines a function to extract the token from the request.
	// Optional. Default: FromAuthHeader("Bearer").
	Extractor extractors.Extractor

	// TokenProcessorFunc processes the token extracted using the Extractor.
	// Optional. Default: nil
	TokenProcessorFunc func(token string) (string, error)

	// KeyFunc provides the public key for JWT verification.
	// It handles algorithm verification and key selection.
	// By default, the github.com/MicahParks/keyfunc/v2 package is used.
	// At least one of the following is required: KeyFunc, JWKSetURLs, SigningKeys, or SigningKey.
	KeyFunc jwt.Keyfunc

	// JWKSetURLs is a list of URLs containing JSON Web Key Sets (JWKS) for signature verification.
	// HTTPS is recommended. The "kid" field in the JWT header and JWKs is mandatory.
	// Default behavior:
	// - Refresh every hour.
	// - Auto-refresh on new "kid" in JWT.
	// - Rate limit refreshes to once every 5 minutes.
	// - Timeout refreshes after 10 seconds.
	// - Refuse a JWK Set larger than 1 MiB once decompressed.
	// - Stop using a set that cannot be refreshed, see JWKSetMaxAge.
	// At least one of the following is required: KeyFunc, JWKSetURLs, SigningKeys, or SigningKey.
	JWKSetURLs []string

	// JWKSetMaxAge is how long a JWK Set stays in use after its last successful
	// refresh while refreshing it fails. From then on its keys are refused until
	// a refresh succeeds. A negative value removes the limit.
	//
	// Optional. Default: 24 * time.Hour
	JWKSetMaxAge time.Duration

	// ParserOptions provides additional options for JWT parsing.
	//
	// This is where per-application claim validation belongs, such as
	// jwt.WithAudience or jwt.WithIssuer: RFC 7519 Section 4.1.3 requires a JWT
	// whose "aud" claim does not identify this application to be rejected, and
	// only the application knows which value that is.
	//
	// Optional. Default: nil
	ParserOptions []jwt.ParserOption

	// KnownCriticalHeaders lists the JWS "crit" header parameters this
	// application understands and processes itself, for example by reading them
	// off the token returned by FromContext.
	//
	// RFC 7515 Section 4.1.11 requires a token that marks a header parameter
	// critical to be rejected unless the recipient understands that parameter,
	// so by default every such token is rejected.
	//
	// An extension that changes how the JWS is parsed or verified cannot be
	// listed here, because the parser has already decoded and verified the
	// token by the time the application sees it. "b64" (RFC 7797) is the one
	// such extension defined for JWS, and naming it panics at New.
	//
	// Optional. Default: nil
	KnownCriticalHeaders []string
}

// SigningKey holds information about the recognized cryptographic keys used to sign JWTs by this program.
type SigningKey struct {
	// JWTAlg is the algorithm used to sign JWTs. If this value is a non-empty string, this will be checked against the
	// "alg" value in the JWT header.
	//
	// https://www.rfc-editor.org/rfc/rfc7518#section-3.1
	JWTAlg string
	// Key is the cryptographic key used to sign JWTs. For supported types, please see
	// https://github.com/golang-jwt/jwt.
	//
	// RFC 7518 requires an HMAC key of at least 256, 384 or 512 bits for HS256,
	// HS384 and HS512, and an RSA key of at least 2048 bits. New panics for a
	// smaller one. Without a JWTAlg it can only ask for the least of these, and
	// a token whose algorithm needs a larger key is refused.
	Key any
}

// makeCfg function will check correctness of supplied configuration
// and will complement it with default values instead of missing ones
func makeCfg(config []Config) (cfg Config) {
	if len(config) > 0 {
		cfg = config[0]
	}
	if cfg.SuccessHandler == nil {
		cfg.SuccessHandler = func(c fiber.Ctx) error {
			return c.Next()
		}
	}
	if cfg.ErrorHandler == nil {
		cfg.ErrorHandler = func(c fiber.Ctx, err error) error {
			if describe(err) == reasonMissing {
				return c.Status(fiber.StatusBadRequest).SendString(ErrMissingToken.Error())
			}
			if fiberErr := asFiberError(err); fiberErr != nil {
				return c.Status(fiberErr.Code).SendString(fiberErr.Message)
			}
			return c.Status(fiber.StatusUnauthorized).SendString("Invalid or expired JWT")
		}
	}
	if cfg.Realm == "" {
		cfg.Realm = "Restricted"
	}
	if cfg.SigningKey.Key == nil && len(cfg.SigningKeys) == 0 && len(cfg.JWKSetURLs) == 0 && cfg.KeyFunc == nil {
		panic("Fiber: JWT middleware configuration: At least one of the following is required: KeyFunc, JWKSetURLs, SigningKeys, or SigningKey.")
	}
	if len(cfg.SigningKeys) > 0 {
		for _, key := range cfg.SigningKeys {
			if key.Key == nil {
				panic("Fiber: JWT middleware configuration: SigningKey.Key cannot be nil")
			}
		}
	}
	if len(cfg.JWKSetURLs) > 0 {
		for i, u := range cfg.JWKSetURLs {
			parsed, err := url.Parse(u)
			if err != nil || parsed.Scheme == "" || parsed.Host == "" {
				panic("Fiber: JWT middleware configuration: Invalid JWK Set URL (must be absolute http/https): " + jwkSetName(i))
			}
			if parsed.Scheme != "https" && parsed.Scheme != "http" {
				panic("Fiber: JWT middleware configuration: Unsupported JWK Set URL scheme: " + parsed.Scheme)
			}
		}
	}
	if cfg.JWKSetMaxAge == 0 {
		cfg.JWKSetMaxAge = 24 * time.Hour
	}
	if cfg.Claims == nil {
		cfg.Claims = jwt.MapClaims{}
	}
	if cfg.Extractor.Extract == nil {
		cfg.Extractor = extractors.FromAuthHeader("Bearer")
	}

	if cfg.KeyFunc == nil {
		if len(cfg.SigningKeys) > 0 || len(cfg.JWKSetURLs) > 0 {
			var givenKeys map[string]keyfunc.GivenKey
			if cfg.SigningKeys != nil {
				givenKeys = make(map[string]keyfunc.GivenKey, len(cfg.SigningKeys))
				for kid, key := range cfg.SigningKeys {
					panicIfUndersized(key)
					givenKeys[kid] = keyfunc.NewGivenCustom(key.Key, keyfunc.GivenKeyOptions{
						Algorithm: key.JWTAlg,
					})
				}
			}
			if len(cfg.JWKSetURLs) > 0 {
				var err error
				cfg.KeyFunc, err = multiKeyfunc(givenKeys, cfg.JWKSetURLs, cfg.JWKSetMaxAge)
				if err != nil {
					panic("Failed to create keyfunc from JWK Set URL: " + err.Error())
				}
			} else {
				cfg.KeyFunc = keyfunc.NewGiven(givenKeys).Keyfunc
			}
		} else {
			panicIfUndersized(cfg.SigningKey)
			cfg.KeyFunc = signingKeyFunc(cfg.SigningKey)
		}
	}
	cfg.KeyFunc = usableKeys(cfg.KeyFunc)

	// An extension that changes how the JWS is parsed cannot be handled by the
	// application, whatever it declares: the parser has already decoded the
	// token by the time anything of yours sees it.
	for _, name := range cfg.KnownCriticalHeaders {
		if _, unprocessable := unprocessableCriticalHeaders[name]; unprocessable {
			panic(fmt.Sprintf("Fiber: JWT middleware configuration: KnownCriticalHeaders cannot contain %q, which changes how the JWS is parsed; tokens carrying it are always rejected", name))
		}
	}

	// RFC 7515 Section 4.1.11 requires critical header parameters to be
	// understood before the JWS is accepted, and github.com/golang-jwt/jwt does
	// not check them. Both guards wrap a caller supplied key function too, so
	// their rules hold however the keys are resolved.
	cfg.KeyFunc = criticalHeaderGuard(tokenGuard(cfg.KeyFunc), knownCriticalHeaders(cfg.KnownCriticalHeaders))

	return cfg
}

// validAlgorithms reports the "alg" header values the configuration accepts, so
// that the parser can reject every other algorithm before a key is looked up.
//
// RFC 8725 Section 3.1 asks a recipient to decide which algorithms are
// acceptable from its own configuration rather than from the token. The key
// functions below already refuse a key whose algorithm does not match, and
// hoisting the check into the parser makes it happen earlier and uniformly.
// Only algorithms the caller pinned are returned: a configuration that does not
// name one keeps whatever the key material allows.
func validAlgorithms(config []Config) []string {
	if len(config) == 0 {
		return nil
	}
	cfg := config[0]

	switch {
	case cfg.KeyFunc != nil, len(cfg.JWKSetURLs) > 0:
		// The caller's key function, or the remote key set, decides which
		// algorithms are acceptable. The configuration does not know them.
		return nil
	case len(cfg.SigningKeys) > 0:
		algorithms := make([]string, 0, len(cfg.SigningKeys))
		for _, key := range cfg.SigningKeys {
			if key.JWTAlg == "" {
				// A single unrestricted key leaves the whole set unrestricted.
				return nil
			}
			if !slices.Contains(algorithms, key.JWTAlg) {
				algorithms = append(algorithms, key.JWTAlg)
			}
		}
		// Map iteration order is random; keep the parser's view stable.
		slices.Sort(algorithms)
		return algorithms
	case cfg.SigningKey.JWTAlg != "":
		return []string{cfg.SigningKey.JWTAlg}
	default:
		return nil
	}
}

// multiKeyfunc resolves keys against several JWK Set URLs at once, giving each
// of them the same refresh policy and taking the first key that matches.
// Configured keys are asked first, not passed as Options.GivenKeys: keyfunc
// merges those into fetched sets without their algorithm, dropping JWTAlg.
func multiKeyfunc(givenKeys map[string]keyfunc.GivenKey, jwkSetURLs []string, maxAge time.Duration) (jwt.Keyfunc, error) {
	sets := make([]*jwkSet, len(jwkSetURLs))
	for i, url := range jwkSetURLs {
		set := new(jwkSet)
		keys, err := keyfunc.Get(url, set.keyfuncOptions(jwkSetName(i), maxAge))
		if err != nil {
			return nil, fmt.Errorf("%s: %s", jwkSetName(i), fetchFailure(err))
		}
		set.JWKS = keys
		sets[i] = set
	}
	given := keyfunc.NewGiven(givenKeys)
	return func(token *jwt.Token) (any, error) {
		key, err := given.Keyfunc(token)
		if !errors.Is(err, keyfunc.ErrKIDNotFound) {
			return key, err
		}
		for _, set := range sets {
			if key, setErr := set.Keyfunc(token); setErr == nil {
				return key, nil
			}
		}
		return nil, err
	}, nil
}

// jwkSet is a JWK Set that keyfunc refreshes. While that fails, keyfunc goes on
// with the keys it has, but a provider may have taken its endpoint down to
// withdraw one. So the set is stale after Config.JWKSetMaxAge.
type jwkSet struct {
	*keyfunc.JWKS
	latest  atomic.Pointer[keyfunc.JWKS] // as fetched last, which JWKS takes over a moment later
	fetched time.Time                    // not locked, as keyfunc makes one refresh at a time
	staleAt atomic.Pointer[time.Time]    // nil unless the last refresh failed
	retry   sync.Mutex
}

// keyfuncOptions is the refresh policy every JWK Set in a configuration is
// fetched under: hourly in the background, rate limited, and re-fetched on a
// key ID the cache has not seen.
func (s *jwkSet) keyfuncOptions(name string, maxAge time.Duration) keyfunc.Options {
	return keyfunc.Options{
		RefreshErrorHandler: func(err error) {
			var limit string
			if maxAge >= 0 {
				staleAt := s.fetched.Add(maxAge)
				s.staleAt.Store(&staleAt)
				limit = " Its keys are accepted until " + staleAt.Format(time.RFC3339) + "."
			}
			log.Printf("Failed to perform background refresh of JWK Set: %s: %s.%s", name, fetchFailure(err), limit)
		},
		RefreshInterval:   time.Hour,
		RefreshRateLimit:  time.Minute * 5,
		RefreshTimeout:    time.Second * 10,
		RefreshUnknownKID: true,
		ResponseExtractor: func(ctx context.Context, resp *http.Response) (json.RawMessage, error) {
			body, err := extractJWKSet(ctx, resp)
			if err != nil {
				return nil, err
			}
			latest, err := parseJWKSet(body)
			if err != nil {
				return nil, fmt.Errorf("parse JWK Set: %w", err)
			}
			s.latest.Store(latest)
			s.fetched = time.Now()
			s.staleAt.Store(nil)
			return body, nil
		},
	}
}

// parseJWKSet parses a JWK Set as keyfunc does next, which reports a body it
// cannot parse only once, as it takes the same one for unchanged the next time,
// and panics over a null key. The result has no key with another "use" than
// signatures: keyfunc refuses those only in a set that it has fetched itself.
func parseJWKSet(body json.RawMessage) (set *keyfunc.JWKS, err error) {
	defer func() {
		if recover() != nil {
			err = errors.New("a key is not an object")
		}
	}()
	if _, err = keyfunc.NewJSON(body); err != nil {
		return nil, err
	}
	var parsed struct {
		Keys []json.RawMessage `json:"keys"`
	}
	if err = json.Unmarshal(body, &parsed); err != nil {
		return nil, err
	}
	parsed.Keys = slices.DeleteFunc(parsed.Keys, func(key json.RawMessage) bool {
		var jwk struct {
			Use keyfunc.JWKUse `json:"use"`
		}
		_ = json.Unmarshal(key, &jwk) // NewJSON has accepted it
		return jwk.Use != keyfunc.UseOmitted && jwk.Use != keyfunc.UseSignature
	})
	if body, err = json.Marshal(parsed); err != nil {
		return nil, err
	}
	return keyfunc.NewJSON(body)
}

// Keyfunc is that of keyfunc.JWKS, except that a stale set has no keys. A token
// then asks for a refresh and waits for it, as one with an unknown key ID does,
// but only one token at a time.
func (s *jwkSet) Keyfunc(token *jwt.Token) (any, error) {
	if s.stale() && s.retry.TryLock() {
		_ = s.Refresh(context.Background(), keyfunc.RefreshOptions{})
		s.retry.Unlock()
	}
	if s.stale() {
		return nil, keyfunc.ErrKIDNotFound
	}
	if _, err := s.JWKS.Keyfunc(token); err != nil {
		return nil, err
	}
	return s.latest.Load().Keyfunc(token)
}

// stale reports whether the keys are too old to be used.
func (s *jwkSet) stale() bool {
	staleAt := s.staleAt.Load()
	return staleAt != nil && !time.Now().Before(*staleAt)
}

// jwkSetName is what messages call a JWK Set. Its URL may hold credentials.
func jwkSetName(i int) string {
	return fmt.Sprintf("JWKSetURLs[%d]", i)
}

// quotedText matches the parts of an error that net/http puts in quotes: the
// URL, and whatever a server sent, which may repeat the URL.
var quotedText = regexp.MustCompile(`"(\\.|[^"\\])*"`)

// fetchFailure describes a failed fetch without those parts, in a single line of
// limited length, as a refused certificate has names of its owner's choice.
func fetchFailure(err error) string {
	return fmt.Sprintf("%.512q", quotedText.ReplaceAllString(err.Error(), "..."))
}

// maxJWKSetSize bounds a JWK Set after decompression; real ones are a few KB.
const maxJWKSetSize = 1 << 20

// extractJWKSet is keyfunc.ResponseExtractorStatusOK with a size limit, and
// hands on only what understoodKeys leaves of the set.
func extractJWKSet(_ context.Context, resp *http.Response) (json.RawMessage, error) {
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("%w: %d", keyfunc.ErrInvalidHTTPStatusCode, resp.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxJWKSetSize+1))
	if err != nil {
		return nil, fmt.Errorf("read JWK Set: %w", err)
	}
	if len(body) > maxJWKSetSize {
		return nil, fmt.Errorf("JWK Set is larger than %d bytes", maxJWKSetSize)
	}
	return understoodKeys(body)
}

// signingKeyFunc returns the key function for a single configured key. A key
// that names an algorithm refuses a token signed with any other, wrapping
// ErrJWTAlg so callers can match on it; this is the check RFC 8725 Section 3.1
// asks for, and validAlgorithms hoists it into the parser where it can.
func signingKeyFunc(key SigningKey) jwt.Keyfunc {
	return func(token *jwt.Token) (any, error) {
		if key.JWTAlg != "" {
			alg, ok := token.Header["alg"].(string)
			if !ok {
				return nil, fmt.Errorf("%w: unexpected jwt signing method: expected: %q: got: missing or unexpected JSON type", ErrJWTAlg, key.JWTAlg)
			}
			if alg != key.JWTAlg {
				return nil, fmt.Errorf("%w: unexpected jwt signing method: expected: %q: got: %q", ErrJWTAlg, key.JWTAlg, alg)
			}
		}
		return key.Key, nil
	}
}

// maxRSAKeySize is the limit crypto/tls sets, in bits. crypto/rsa leaves one to
// its caller: it verifies in time that grows with the square of the size, and
// whoever serves a JWK Set chooses the size.
const maxRSAKeySize = 8192

// usableKeys wraps a key function, whatever it gets its keys from, so that no
// token is verified with an unusable one.
func usableKeys(next jwt.Keyfunc) jwt.Keyfunc {
	return func(token *jwt.Token) (any, error) {
		key, err := next(token)
		if err != nil {
			return nil, err
		}
		if set, ok := key.(jwt.VerificationKeySet); ok && slices.ContainsFunc(set.Keys, unusable) {
			// The others stay. Cloned because requests may share the set.
			set.Keys = slices.DeleteFunc(slices.Clone(set.Keys), unusable)
			return set, nil
		}
		if unusable(key) {
			return nil, fmt.Errorf("%w: it is empty, or an RSA key of more than %d bits", jwt.ErrInvalidKey, maxRSAKeySize)
		}
		return key, nil
	}
}

// unusable reports whether a key is too large, or empty, which is what a lookup
// without a match returns: anyone can sign with an empty secret, and verifying
// with a public key that is not there panics.
func unusable(key jwt.VerificationKey) bool {
	switch key := key.(type) {
	case []byte:
		return len(key) == 0
	case *rsa.PublicKey:
		return key == nil || key.N == nil || key.N.BitLen() > maxRSAKeySize
	case *ecdsa.PublicKey:
		return key == nil || key.Curve == nil || key.X == nil || key.Y == nil //nolint:staticcheck // Verify panics without them
	}
	return false
}
