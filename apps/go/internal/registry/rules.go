package registry

import (
	"time"

	"shutter/internal/protocol"
	"shutter/internal/schema"
)

// APITokenUseResolution is how seldom an API token's last use is rewritten: a
// request writes it only when the stored value is older than this, so a client
// polling every few seconds costs one write a minute rather than one per request.
const APITokenUseResolution = time.Minute

// apiTokenUseIsStale reports whether a token last used at lastUsedAt is due a
// new last-use time at now.
func apiTokenUseIsStale(lastUsedAt *time.Time, now time.Time) bool {
	return lastUsedAt == nil || now.Sub(*lastUsedAt) >= APITokenUseResolution
}

// applyResolverChange is the resolver list after one change, with the
// identifier rules applied.
func applyResolverChange(policy protocol.SpacePolicy, change ResolverChange) ([]protocol.Resolver, error) {
	_, exists := policy.ResolverNamed(change.ResolverID)
	if change.Create && exists {
		return nil, &Error{Code: CodeConflict, Message: "a resolver with that identifier already exists"}
	}
	if !change.Create && !exists {
		return nil, &Error{Code: CodeNotFound, Message: "the resolver does not exist"}
	}
	if change.Resolver != nil && change.Resolver.ID != change.ResolverID {
		return nil, invalid("the resolver identifier cannot change")
	}

	resolvers := make([]protocol.Resolver, 0, len(policy.Resolvers)+1)
	for _, resolver := range policy.Resolvers {
		if resolver.ID != change.ResolverID {
			resolvers = append(resolvers, resolver)
		}
	}
	if change.Resolver != nil {
		resolvers = append(resolvers, *change.Resolver)
	}

	return resolvers, nil
}

// credentialPlan says which credentials a write stores: the supplied ones,
// sealed fresh, and the ones to carry over untouched. Only identifiers are
// needed for the latter, so a write never opens a credential it is not replacing.
type credentialPlan struct {
	// supplied holds one input per resolver, in the order each resolver was first named.
	supplied []ResolverCredentialInput
	kept     []string
}

// planResolverCredentials pairs every s3 resolver of a policy with its
// credential: the supplied one when present, otherwise the one already stored
// under the same resolver ID.
func planResolverCredentials(policy protocol.SpacePolicy, supplied []ResolverCredentialInput, existing map[string]struct{}) (credentialPlan, error) {
	isS3 := map[string]struct{}{}
	for _, resolver := range policy.Resolvers {
		if resolver.Type == protocol.ResolverS3 {
			isS3[resolver.ID] = struct{}{}
		}
	}

	plan := credentialPlan{}
	position := map[string]int{}
	for _, input := range supplied {
		if _, takesCredential := isS3[input.ResolverID]; !takesCredential {
			return credentialPlan{}, invalid("resolver " + input.ResolverID + " takes no credential")
		}
		if !accessKeyIDPattern.MatchString(input.AccessKeyID) {
			return credentialPlan{}, invalid("an S3 access key ID is not valid")
		}
		if length := schema.Length(input.SecretAccessKey); length == 0 || length > 256 {
			return credentialPlan{}, invalid("an S3 secret access key is not valid")
		}

		if index, repeated := position[input.ResolverID]; repeated {
			plan.supplied[index] = input
		} else {
			position[input.ResolverID] = len(plan.supplied)
			plan.supplied = append(plan.supplied, input)
		}
	}

	for _, resolver := range policy.Resolvers {
		if resolver.Type != protocol.ResolverS3 {
			continue
		}
		if _, isSupplied := position[resolver.ID]; isSupplied {
			continue
		}
		if _, stored := existing[resolver.ID]; !stored {
			return credentialPlan{}, invalid("resolver " + resolver.ID + " needs an S3 credential")
		}
		plan.kept = append(plan.kept, resolver.ID)
	}

	return plan, nil
}

// rejectRetiredResolvers refuses the retired uploadthing kind, which is still
// parsed for old snapshots but can no longer be stored.
func rejectRetiredResolvers(policy protocol.SpacePolicy) error {
	for _, resolver := range policy.Resolvers {
		if resolver.Type == protocol.ResolverUploadThing {
			return invalid("resolver " + resolver.ID + " uses the retired uploadthing kind; use a template")
		}
	}

	return nil
}
