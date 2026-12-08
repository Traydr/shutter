// Package registry is the Space Registry: every Space's policy, API-token
// hashes, sealed Capability Keys, and sealed resolver credentials, kept in
// Postgres. Control reads it for every Space-scoped request and keeps no policy
// cache; the one memo is the Edge snapshot, kept per registry generation.
package registry

import (
	"context"
	"time"

	"shutter/internal/protocol"
)

// Status is whether a Space still serves requests.
type Status string

const (
	StatusActive         Status = "active"
	StatusDecommissioned Status = "decommissioned"
)

// SpaceRecord is one stored Space.
type SpaceRecord struct {
	Policy    protocol.SpacePolicy
	Status    Status
	CreatedAt time.Time
	UpdatedAt time.Time
	// DecommissionedAt is nil for an active Space.
	DecommissionedAt *time.Time
}

// ResolverCredentialInput is a read-only S3 credential an operator supplies for one s3 resolver.
type ResolverCredentialInput struct {
	ResolverID      string
	AccessKeyID     string
	SecretAccessKey string
}

// ResolverCredentialSummary is what the admin surface may show about a stored credential: never the secret.
type ResolverCredentialSummary struct {
	ResolverID  string
	AccessKeyID string
	UpdatedAt   time.Time
}

// ResolverCredential is an opened credential, read only by Control's presigner.
type ResolverCredential struct {
	AccessKeyID     string
	SecretAccessKey string
}

// PolicyUpdate is the part of a policy that may change after creation.
type PolicyUpdate struct {
	Qualities            []int
	DefaultQuality       int
	AllowedSourceOrigins []protocol.SourceOriginRule
	// Resolvers is the full resolver list. Nil keeps the stored resolvers
	// exactly as they are under the Space lock, so a policy edit cannot undo a
	// resolver change that landed between the operator's read and their save.
	Resolvers *[]protocol.Resolver
	// ResolverCredentials are for s3 resolvers in Resolvers. An s3 resolver
	// without an entry keeps the credential it has; a new one must supply it.
	ResolverCredentials []ResolverCredentialInput
}

// APITokenSummary is an API token's audit record. The token itself is shown
// once, when it is issued.
type APITokenSummary struct {
	ID            int64
	Label         string
	DisplayPrefix string
	CreatedAt     time.Time
	LastUsedAt    *time.Time
	RevokedAt     *time.Time
}

// CapabilityKeySummary is a Capability Key's audit record.
type CapabilityKeySummary struct {
	ID         int64
	KeyID      string
	AcceptedAt time.Time
	DisabledAt *time.Time
}

// IssuedAPIToken is a new API token with its secret.
type IssuedAPIToken struct {
	APITokenSummary
	Token string
}

// IssuedCapabilityKey is a new Capability Key with its base64url key material.
type IssuedCapabilityKey struct {
	CapabilityKeySummary
	Key string
}

// Mutation is the result of one registry write and the generation it produced.
type Mutation[T any] struct {
	Generation int64
	Value      T
}

// Generation is the registry's write counter. Every write bumps it in its own
// transaction, so an out-of-band SQL edit must bump it too.
type Generation struct {
	Generation int64
	UpdatedAt  time.Time
}

// CapabilityKey is one accepted Capability Key, opened.
type CapabilityKey struct {
	KeyID string
	Key   []byte
}

// CapabilityKeys are a Space's accepted keys, oldest first.
type CapabilityKeys []CapabilityKey

// Lookup returns the key with the identifier.
func (keys CapabilityKeys) Lookup(keyID string) ([]byte, bool) {
	for _, key := range keys {
		if key.KeyID == keyID {
			return key.Key, true
		}
	}

	return nil, false
}

// EdgeSnapshot is every active Space with its policy and accepted keys, read as
// one snapshot at one generation.
type EdgeSnapshot struct {
	Generation        int64
	RegistryUpdatedAt time.Time
	Spaces            []protocol.SpacePolicy
	// CapabilityKeys holds each Space's keys by Space ID; every Space in Spaces has an entry.
	CapabilityKeys map[string]CapabilityKeys
}

// Grant is what an authorized Space request acts with: the Space's active policy.
type Grant struct {
	Policy protocol.SpacePolicy
}

// Authorization is a Grant plus the Space's accepted Capability Keys, opened.
type Authorization struct {
	Policy         protocol.SpacePolicy
	CapabilityKeys CapabilityKeys
}

// SpaceRequest is an application request against one Space.
type SpaceRequest struct {
	SpaceID string
	// Token is the bearer token the request carried; HasToken is false when it carried none.
	Token    string
	HasToken bool
}

// Access is the one answer to "may this request act on this Space?". Missing is
// returned only after a successful query confirmed the active Space does not
// exist; a registry failure is an error instead, so a caller cannot fail open.
type Access int

const (
	AccessMissing Access = iota
	AccessUnauthorized
	AccessAuthorized
)

// CredentialOutcome says how a resolver credential read went.
type CredentialOutcome int

const (
	// CredentialUnread asks a resolution to read the credential itself.
	CredentialUnread CredentialOutcome = iota
	CredentialOpened
	// CredentialUnreadable is a stored envelope that would not open. It is
	// reported rather than returned as an error, so the resolution that needs
	// it fails and the policy read does not.
	CredentialUnreadable
	CredentialAbsent
)

// CredentialRead is a resolver credential as the policy read that carried it found it.
type CredentialRead struct {
	Outcome    CredentialOutcome
	Credential ResolverCredential
}

// ResolverRead is an active policy read in the same statement as the
// credential of the one resolver a request names.
type ResolverRead struct {
	Policy     protocol.SpacePolicy
	Credential CredentialRead
}

// ResolverChange is one resolver change: the resolver after the change and its credential.
type ResolverChange struct {
	ResolverID string
	// Resolver is the resolver to store; nil removes it.
	Resolver   *protocol.Resolver
	Credential *ResolverCredentialInput
	// Create refuses with a conflict when the identifier is taken; otherwise the resolver must exist.
	Create bool
}

// ErrorCode classifies a refused registry operation.
type ErrorCode string

const (
	CodeConflict    ErrorCode = "conflict"
	CodeInvalid     ErrorCode = "invalid"
	CodeNotFound    ErrorCode = "not_found"
	CodeUnavailable ErrorCode = "unavailable"
)

// Error is a registry operation refused for a reason the operator can act on.
// Its message names no secret, locator, or upstream response. Any other error
// from a registry method is a fault.
type Error struct {
	Code    ErrorCode
	Message string
}

func (err *Error) Error() string { return err.Message }

// Transaction is the part of the registry an import runs inside one transaction.
type Transaction interface {
	LoadEdgeSnapshot(ctx context.Context) (*EdgeSnapshot, error)
	// CreateSpace stores a new Space. The policy is validated again here.
	CreateSpace(ctx context.Context, policy protocol.SpacePolicy, credentials []ResolverCredentialInput) (Mutation[SpaceRecord], error)
	// IssueAPIToken stores a token for the Space: supplied when it is not nil, generated otherwise.
	IssueAPIToken(ctx context.Context, spaceID string, label string, supplied *string) (Mutation[IssuedAPIToken], error)
	VerifyAPIToken(ctx context.Context, spaceID string, token string) (bool, error)
	// AddCapabilityKey stores a key for the Space: supplied when it is not nil, generated otherwise.
	AddCapabilityKey(ctx context.Context, spaceID string, keyID string, supplied []byte) (Mutation[IssuedCapabilityKey], error)
}

// Registry is the Space Registry contract Control's routes are written against.
// A method that looks one thing up returns nil, with a nil error, when it does not exist.
type Registry interface {
	Transaction

	// WithTransaction runs work against one transaction and commits it when work returns nil.
	WithTransaction(ctx context.Context, work func(Transaction) error) error
	Generation(ctx context.Context) (Generation, error)
	// Space returns the record for a Space of any status.
	Space(ctx context.Context, spaceID string) (*SpaceRecord, error)
	ActiveSpacePolicy(ctx context.Context, spaceID string) (*protocol.SpacePolicy, error)
	// ActiveResolverRead returns the active policy and the credential of the
	// named resolver in one read, so both come from the same snapshot.
	ActiveResolverRead(ctx context.Context, spaceID string, resolverID string) (*ResolverRead, error)
	// SpaceAuthorization returns policy and accepted Capability Keys for a Space
	// of any status: an Executor claim may complete work accepted before the
	// Space was decommissioned (ADR 0022).
	SpaceAuthorization(ctx context.Context, spaceID string) (*Authorization, error)
	// AuthorizeSpaceRequest authorizes an application request. The grant is nil unless access is authorized.
	AuthorizeSpaceRequest(ctx context.Context, request SpaceRequest) (Access, *Grant, error)
	// AuthorizeSpaceRequestWithKeys is the same answer with the Space's accepted
	// Capability Keys opened. Only a route that verifies a Source Capability
	// asks for them, so the rest never unseal a key.
	AuthorizeSpaceRequestWithKeys(ctx context.Context, request SpaceRequest) (Access, *Authorization, error)
	ListSpaces(ctx context.Context) ([]SpaceRecord, error)
	EditSpace(ctx context.Context, spaceID string, update PolicyUpdate) (Mutation[SpaceRecord], error)
	// EditResolver adds, replaces, or removes one resolver under the Space lock.
	EditResolver(ctx context.Context, spaceID string, change ResolverChange) (Mutation[SpaceRecord], error)
	DecommissionSpace(ctx context.Context, spaceID string) (Mutation[SpaceRecord], error)
	ListAPITokens(ctx context.Context, spaceID string) ([]APITokenSummary, error)
	RevokeAPIToken(ctx context.Context, spaceID string, tokenID int64) (Mutation[APITokenSummary], error)
	ListCapabilityKeys(ctx context.Context, spaceID string) ([]CapabilityKeySummary, error)
	DisableCapabilityKey(ctx context.Context, spaceID string, keyID string) (Mutation[CapabilityKeySummary], error)
	ListResolverCredentials(ctx context.Context, spaceID string) ([]ResolverCredentialSummary, error)
	// ResolverCredential opens the credential of one s3 resolver on a Space of
	// any status, so a claim accepted before decommissioning can still presign.
	ResolverCredential(ctx context.Context, spaceID string, resolverID string) (*ResolverCredential, error)
}
