package spnego

import "errors"

// ErrConfigInvalidOfKeytabLookupFunctionRequired is returned when Config has no KeytabLookup
// and sets neither FallbackToSystemKeytab nor UserToUserKeys
var ErrConfigInvalidOfKeytabLookupFunctionRequired = errors.New("config invalid: keytab lookup function is required")

// ErrLookupKeytabFailed is returned when the keytab lookup fails
var ErrLookupKeytabFailed = errors.New("keytab lookup failed")

// ErrConfigInvalidOfAtLeastOneKeytabFileRequired is returned when no keytab
// files are given, or one path is empty — an unset environment variable.
var ErrConfigInvalidOfAtLeastOneKeytabFileRequired = errors.New("config invalid: at least one keytab file required")

// ErrLoadKeytabFileFailed is returned when load keytab files failed
var ErrLoadKeytabFileFailed = errors.New("load keytab failed")

// ErrUnsupportedKeytabResidualType is returned when KRB5_KTNAME names a keytab
// type that is not backed by a plain file, such as KEYRING or MEMORY.
var ErrUnsupportedKeytabResidualType = errors.New("unsupported keytab residual type")

// ErrConfigInvalidOfNegativeMaxClockSkew is returned when Config.MaxClockSkew
// is negative, which is otherwise indistinguishable from unset.
var ErrConfigInvalidOfNegativeMaxClockSkew = errors.New("config invalid: max clock skew must not be negative")

// ErrConfigInvalidOfKeytabPrincipalRealm is returned for an "@REALM" suffix,
// which gokrb5 drops silently — pinning a different principal than written.
var ErrConfigInvalidOfKeytabPrincipalRealm = errors.New("config invalid: keytab principal must not include a realm")

// ErrConfigInvalidOfRequiredPAC is returned when Config.RequirePAC and
// DisablePACDecoding are both set, which would refuse everyone.
var ErrConfigInvalidOfRequiredPAC = errors.New("config invalid: requiring a PAC takes decoding it")

// ErrConfigInvalidOfStorageRequired is returned by New when StrictCompliance is set without a
// Storage. RFC 4120 section 3.2.3 requires servers with the same key to share one, and only the
// application knows which servers those are.
var ErrConfigInvalidOfStorageRequired = errors.New("config invalid: strict compliance takes a storage that all servers with the same key share")

// ErrConfigInvalidOfStorageWithoutIncrement is returned by New when Config.Storage does not
// implement fiber.IncrementStorage. Without atomic counters, two servers could accept the same
// request.
var ErrConfigInvalidOfStorageWithoutIncrement = errors.New("config invalid: the storage does not implement fiber.IncrementStorage")

// errNilKeytab is returned when a KeytabLookupFunc reports success but yields
// no keytab. It is internal: callers see ErrLookupKeytabFailed.
var errNilKeytab = errors.New("keytab lookup returned no keytab")

// ErrSPNEGOHandlerFailed is returned, and passed to Config.OnError, when the middleware fails
// while authenticating. Either New of the SessionManager could not store a session, in which
// case its error is wrapped, or something panicked. That includes the SessionManager, the
// Storage, UserToUserKeys, ChannelBindings and CheckTicket.
//
// A failed Get does not end up here: the request falls through to full validation.
var ErrSPNEGOHandlerFailed = errors.New("spnego handler reported an internal failure")

// ErrUserToUserKeysFailed is returned, and passed to Config.OnError, when
// Config.UserToUserKeys fails. It wraps that error.
var ErrUserToUserKeysFailed = errors.New("user-to-user keys failed")

// ErrStorageFailed is returned, and passed to Config.OnError, when Config.Storage fails. It
// wraps the error of the Storage.
var ErrStorageFailed = errors.New("storage failed")
