// Package resolvers is the one place Control turns a Source Resolver reference
// into a fetch location (ADR 0025). Templates expand in memory; s3 references
// are presigned with the resolver's credential, which never leaves this process.
package resolvers

import (
	"context"
	"errors"
	"net/url"
	"time"

	"shutter/internal/objectstore"
	"shutter/internal/protocol"
	"shutter/internal/registry"
)

// ResolveLifetime is how long a presigned locator minted for an optimization
// or delivery miss stays valid.
const ResolveLifetime = 10 * time.Minute

// MasterReadExpiry is how long a presigned Master Preview read stays valid.
const MasterReadExpiry = time.Minute

// Outcome says how a resolution ended.
type Outcome int

const (
	// Resolved carries a Source ID, a locator, and when the locator expires.
	Resolved Outcome = iota
	// NotFound is no such resolver on the Space, or a reference outside its grammar.
	NotFound
	// NotAllowed is an expansion that left the Space's allowed origins; the
	// policy parser should have refused the resolver.
	NotAllowed
	// ConfigurationError is an s3 resolver without a usable credential.
	ConfigurationError
)

// Input is one reference to resolve.
type Input struct {
	Policy     protocol.SpacePolicy
	ResolverID string
	Reference  []string
	// Lifetime is the presign lifetime of an s3 resolver; a template locator does not expire.
	Lifetime time.Duration
	Now      time.Time
	// Credential is the credential of the resolver, as the read that returned
	// the policy found it. The zero value, CredentialUnread, has an s3
	// resolution read the credential itself.
	Credential registry.CredentialRead
}

// Resolution is the result of resolving one reference. Only a Resolved outcome
// carries the other fields.
type Resolution struct {
	Outcome   Outcome
	SourceID  string
	Locator   string
	ExpiresAt time.Time
}

// Service resolves references.
type Service interface {
	Resolve(ctx context.Context, input Input) (Resolution, error)
}

// CredentialReader reads the credential of one s3 resolver; the Space Registry is one.
type CredentialReader interface {
	ResolverCredential(ctx context.Context, spaceID string, resolverID string) (*registry.ResolverCredential, error)
}

// Presign signs a read of one object of an s3 resolver's bucket.
type Presign func(resolver protocol.Resolver, credential registry.ResolverCredential, key string, lifetime time.Duration, at time.Time) (string, error)

// PresignS3 is the production Presign: Signature Version 4 in the query, under
// the resolver's endpoint, region, and addressing style.
func PresignS3(resolver protocol.Resolver, credential registry.ResolverCredential, key string, lifetime time.Duration, at time.Time) (string, error) {
	endpoint, err := url.Parse(resolver.Endpoint)
	if err != nil {
		return "", objectstore.ErrPresign
	}

	return objectstore.PresignGet(objectstore.GetPresign{
		Endpoint:        endpoint,
		Region:          resolver.Region,
		Bucket:          resolver.Bucket,
		PathStyle:       resolver.PathStyle,
		AccessKeyID:     credential.AccessKeyID,
		SecretAccessKey: credential.SecretAccessKey,
		Key:             key,
		Expires:         lifetime,
		At:              at,
	})
}

// ErrCredentialUnreadable reports a stored resolver credential that would not open.
var ErrCredentialUnreadable = errors.New("the resolver credential could not be opened")

type service struct {
	credentials CredentialReader
	presign     Presign
}

// New builds the resolver service.
func New(credentials CredentialReader, presign Presign) Service {
	return &service{credentials: credentials, presign: presign}
}

// credential is the credential an s3 resolution signs with: the one read beside
// the policy, or a fresh read. It is nil when the resolver has none.
func (resolving *service) credential(ctx context.Context, input Input, resolverID string) (*registry.ResolverCredential, error) {
	switch input.Credential.Outcome {
	case registry.CredentialOpened:
		opened := input.Credential.Credential

		return &opened, nil
	case registry.CredentialAbsent:
		return nil, nil
	case registry.CredentialUnreadable:
		return nil, ErrCredentialUnreadable
	default:
		return resolving.credentials.ResolverCredential(ctx, input.Policy.ID, resolverID)
	}
}

func (resolving *service) Resolve(ctx context.Context, input Input) (Resolution, error) {
	resolver, found := input.Policy.ResolverNamed(input.ResolverID)
	if !found {
		return Resolution{Outcome: NotFound}, nil
	}
	reference, accepted := protocol.ParseSourceReference(resolver, input.Reference)
	if !accepted {
		return Resolution{Outcome: NotFound}, nil
	}

	var locator string
	if resolver.Type == protocol.ResolverS3 {
		credential, err := resolving.credential(ctx, input, resolver.ID)
		if err != nil {
			return Resolution{}, err
		}
		if credential == nil {
			return Resolution{Outcome: ConfigurationError}, nil
		}

		object, err := protocol.ExpandS3Resolver(resolver, reference.Values)
		if err != nil {
			return Resolution{}, err
		}
		locator, err = resolving.presign(resolver, *credential, object.Key, input.Lifetime, input.Now)
		if err != nil {
			return Resolution{}, err
		}
	} else {
		expanded, err := protocol.ExpandPublicResolver(resolver, reference.Values)
		if err != nil {
			return Resolution{}, err
		}
		locator = expanded
	}

	if _, err := protocol.ValidateSourceLocator(locator, input.Policy.AllowedSourceOrigins); err != nil {
		return Resolution{Outcome: NotAllowed}, nil
	}

	return Resolution{
		Outcome:   Resolved,
		SourceID:  reference.SourceID,
		Locator:   locator,
		ExpiresAt: input.Now.Add(input.Lifetime),
	}, nil
}

// MasterStore presigns reads of Master Previews in the Media Store.
type MasterStore interface {
	PresignGet(key string) (string, error)
}

type masterStore struct{ client *objectstore.Client }

// NewMasterStore presigns against the Media Store bucket.
func NewMasterStore(client *objectstore.Client) MasterStore {
	return masterStore{client: client}
}

func (store masterStore) PresignGet(key string) (string, error) {
	return store.client.PresignGet(key, MasterReadExpiry)
}
