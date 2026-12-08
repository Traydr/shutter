package app

import (
	"context"
	"errors"
	"fmt"
	"io"
	"sync/atomic"

	"github.com/jackc/pgx/v5/pgxpool"

	"shutter/internal/protocol"
	"shutter/internal/registry"
)

// PreflightFailure is one thing a running Control could not read. Kind says
// what; neither field ever holds a secret, a token, a locator, or key material.
type PreflightFailure struct {
	// SpaceID is "" for a failure that is not about one Space.
	SpaceID string
	Kind    string
}

// PreflightReport is what a preflight read and what it could not.
type PreflightReport struct {
	Spaces              int
	ActiveSpaces        int
	Generation          int64
	CapabilityKeys      int
	ResolverCredentials int
	APITokens           int
	Failures            []PreflightFailure
}

// OK reports a registry this implementation reads in full.
func (report PreflightReport) OK() bool { return len(report.Failures) == 0 }

// Write prints the report: one line per category, then one line per failure.
func (report PreflightReport) Write(out io.Writer) {
	failedSpaces := map[string]struct{}{}
	for _, failure := range report.Failures {
		if failure.SpaceID != "" {
			failedSpaces[failure.SpaceID] = struct{}{}
		}
	}

	fmt.Fprintf(out, "spaces: %d read, %d active, %d with failures\n", report.Spaces, report.ActiveSpaces, len(failedSpaces))
	fmt.Fprintf(out, "capability keys: %d opened\n", report.CapabilityKeys)
	fmt.Fprintf(out, "resolver credentials: %d opened\n", report.ResolverCredentials)
	fmt.Fprintf(out, "api tokens: %d read\n", report.APITokens)
	fmt.Fprintf(out, "registry generation: %d\n", report.Generation)

	fmt.Fprintf(out, "failures: %d\n", len(report.Failures))
	for _, failure := range report.Failures {
		if failure.SpaceID == "" {
			fmt.Fprintf(out, "failure: %s\n", failure.Kind)
		} else {
			fmt.Fprintf(out, "failure: space %s: %s\n", failure.SpaceID, failure.Kind)
		}
	}
}

// policyFailure names why a stored policy did not load. A policy violation is
// reported with the parser's own message, which names fields and identifiers
// and never a value an operator would have to keep secret.
func policyFailure(err error) string {
	var violation *protocol.PolicyError
	if errors.As(err, &violation) {
		return "the stored policy is not valid here: " + violation.Message
	}

	return "the Space could not be read"
}

// Preflight reads everything a running Control would need from the registry on
// pool and reports what did not parse or open: every Space's policy, its
// Capability Keys, its resolver credentials, and its API token records, then
// the Edge snapshot as a whole. It writes nothing. The error is for a registry
// that could not be read at all.
func Preflight(ctx context.Context, pool *pgxpool.Pool, encryptionKey []byte) (PreflightReport, error) {
	var excluded atomic.Int64
	reader, err := registry.NewPostgres(pool, registry.Options{
		EncryptionKey: encryptionKey,
		OnUndecryptableKeys: func(scope registry.KeyReadScope, count int) {
			if scope == registry.ScopeSpaceAuthorization {
				excluded.Add(int64(count))
			}
		},
	})
	if err != nil {
		return PreflightReport{}, err
	}
	defer reader.Wait()

	rows, err := pool.Query(ctx, `select space_id from spaces order by id`)
	if err != nil {
		return PreflightReport{}, fmt.Errorf("list the Spaces: %w", err)
	}
	spaceIDs := []string{}
	for rows.Next() {
		var spaceID string
		if err := rows.Scan(&spaceID); err != nil {
			rows.Close()

			return PreflightReport{}, fmt.Errorf("list the Spaces: %w", err)
		}
		spaceIDs = append(spaceIDs, spaceID)
	}
	if err := rows.Err(); err != nil {
		return PreflightReport{}, fmt.Errorf("list the Spaces: %w", err)
	}

	report := PreflightReport{Spaces: len(spaceIDs), Failures: []PreflightFailure{}}
	fail := func(spaceID string, kind string) {
		report.Failures = append(report.Failures, PreflightFailure{SpaceID: spaceID, Kind: kind})
	}

	for _, spaceID := range spaceIDs {
		record, err := reader.Space(ctx, spaceID)
		if err != nil || record == nil {
			fail(spaceID, policyFailure(err))

			continue
		}
		if record.Status == registry.StatusActive {
			report.ActiveSpaces++
		}

		excluded.Store(0)
		authorization, err := reader.SpaceAuthorization(ctx, spaceID)
		switch {
		case err != nil || authorization == nil:
			fail(spaceID, "the Capability Keys could not be read")
		default:
			report.CapabilityKeys += len(authorization.CapabilityKeys)
			if unopened := excluded.Load(); unopened > 0 {
				fail(spaceID, fmt.Sprintf("%d Capability Keys could not be opened", unopened))
			}
		}

		credentials, err := reader.ListResolverCredentials(ctx, spaceID)
		if err != nil {
			fail(spaceID, "the resolver credentials could not be listed")
		}
		stored := map[string]struct{}{}
		for _, summary := range credentials {
			stored[summary.ResolverID] = struct{}{}
			credential, err := reader.ResolverCredential(ctx, spaceID, summary.ResolverID)
			if err != nil || credential == nil {
				fail(spaceID, "the credential of resolver "+summary.ResolverID+" could not be opened")

				continue
			}
			report.ResolverCredentials++
		}
		// The schema stores a credential with every s3 resolver, so one without
		// is a row this implementation does not see as the database does.
		for _, resolver := range record.Policy.Resolvers {
			if _, has := stored[resolver.ID]; resolver.Type == protocol.ResolverS3 && !has && err == nil {
				fail(spaceID, "resolver "+resolver.ID+" has no stored credential")
			}
		}

		tokens, err := reader.ListAPITokens(ctx, spaceID)
		if err != nil {
			fail(spaceID, "the API token records could not be read")
		}
		report.APITokens += len(tokens)
	}

	generation, err := reader.Generation(ctx)
	if err != nil {
		fail("", "the registry generation could not be read")
	}
	report.Generation = generation.Generation

	if _, err := reader.ListSpaces(ctx); err != nil {
		fail("", "the Space list could not be read as one")
	}
	if _, err := reader.LoadEdgeSnapshot(ctx); err != nil {
		fail("", "the Edge snapshot could not be built")
	}

	return report, nil
}
