package registry

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"shutter/internal/clock"
	"shutter/internal/database"
	"shutter/internal/protocol"
	"shutter/internal/schema"
)

// KeyReadScope names the registry read that excluded undecryptable Capability Keys.
type KeyReadScope string

const (
	ScopeSpaceAuthorization KeyReadScope = "space_authorization"
	ScopeEdgeSnapshot       KeyReadScope = "edge_snapshot"
)

// Options configures a Postgres registry.
type Options struct {
	// EncryptionKey is the 32-byte registry encryption key, as
	// DecodeEncryptionKey returns it. Without one the registry still serves
	// policies and API tokens, and every operation that seals or opens a secret
	// is refused as unavailable.
	EncryptionKey []byte
	// Clock stamps every write; the system clock when nil.
	Clock clock.Clock
	// Random supplies tokens, Capability Keys, and nonces; crypto/rand when nil.
	Random io.Reader
	// OnUndecryptableKeys receives the count of Capability Keys a read excluded
	// because they could not be opened. The count and scope are the whole
	// message: no identifier leaves the registry through it. Nil reports nothing.
	OnUndecryptableKeys func(scope KeyReadScope, count int)
}

// snapshotBuild is one Edge snapshot rebuild and the generation the requests
// waiting on it observed.
type snapshotBuild struct {
	generation int64
	done       chan struct{}
	snapshot   *EdgeSnapshot
	err        error
}

// shared is the state every view of one registry has in common.
type shared struct {
	mutex sync.Mutex
	// memo is the last Edge snapshot built outside a transaction; it carries
	// the generation it was read at.
	memo  *EdgeSnapshot
	build *snapshotBuild
	// usageWrites counts API token usage writes in flight.
	usageWrites sync.WaitGroup
}

// Postgres is the Space Registry on Postgres. It keeps the tables, statements,
// and sealed envelopes of the Node Control it replaced, so it serves a
// database that service wrote.
//
// # API tokens
//
// A token is a Go string holding the text the Node Control would see. Node
// reads an Authorization header as latin1, so a header byte of 0x80 or above
// reaches it as the code point of the same number; the HTTP layer must hand
// this registry that text (each such byte re-encoded as the two-byte UTF-8 form
// of U+0080 to U+00FF), not the raw header bytes. The registry counts the
// token's length in UTF-16 code units and hashes its UTF-8 bytes, which is what
// Node's `createHash("sha256").update(token, "utf8")` hashes. An ASCII token
// needs no conversion.
//
// # Errors
//
// A refusal an operator can act on is an *Error. A policy the protocol's parser
// refuses is a *protocol.PolicyError, on a write and, as in the Node Control, on
// a read of a stored row that no longer parses. Anything else is a fault.
type Postgres struct {
	pool *pgxpool.Pool
	// tx is set on the view a caller-owned transaction works through.
	tx     pgx.Tx
	sealer *Sealer
	now    clock.Clock
	random io.Reader
	report func(scope KeyReadScope, count int)
	shared *shared
}

var _ Registry = (*Postgres)(nil)

// NewPostgres builds the registry on a pool. It opens no connection.
func NewPostgres(pool *pgxpool.Pool, options Options) (*Postgres, error) {
	registry := &Postgres{
		pool:   pool,
		now:    options.Clock,
		random: options.Random,
		report: options.OnUndecryptableKeys,
		shared: &shared{},
	}
	if registry.now == nil {
		registry.now = clock.System
	}
	if registry.random == nil {
		registry.random = rand.Reader
	}
	if registry.report == nil {
		registry.report = func(KeyReadScope, int) {}
	}
	if options.EncryptionKey != nil {
		sealer, err := NewSealer(options.EncryptionKey, registry.random)
		if err != nil {
			return nil, err
		}
		registry.sealer = sealer
	}

	return registry, nil
}

// Wait blocks until every API token usage write in flight has finished. Usage
// writes are sent off the response path; a test, or a shutdown that wants them
// to land before the pool closes, waits here.
func (registry *Postgres) Wait() {
	registry.shared.usageWrites.Wait()
}

func notFound(message string) *Error { return &Error{Code: CodeNotFound, Message: message} }

var (
	errMetadataMissing = errors.New("Space Registry metadata is not initialized")
	errLockedSpaceGone = errors.New("the locked Space could not be loaded")
	// errSnapshotBuildAbandoned answers the requests that shared an Edge
	// snapshot rebuild which ended without a result.
	errSnapshotBuildAbandoned = errors.New("the Edge snapshot rebuild did not finish")
)

func (registry *Postgres) encryption() (*Sealer, error) {
	if registry.sealer == nil {
		return nil, &Error{Code: CodeUnavailable, Message: "Capability Key encryption is not configured"}
	}

	return registry.sealer, nil
}

// read runs one statement's worth of work. Each read is one statement, so
// outside a caller-owned transaction it needs none.
func (registry *Postgres) read(ctx context.Context, work func(database.Queryer) error) error {
	if registry.tx != nil {
		return work(registry.tx)
	}

	acquireContext, cancel := context.WithTimeout(ctx, database.AcquireTimeout)
	connection, err := registry.pool.Acquire(acquireContext)
	cancel()
	if err != nil {
		return fmt.Errorf("acquire a database connection: %w", err)
	}
	defer connection.Release()

	return work(connection)
}

func (registry *Postgres) write(ctx context.Context, work func(database.Queryer) error) error {
	if registry.tx != nil {
		return work(registry.tx)
	}

	return database.Transact(ctx, registry.pool, database.ReadWrite, func(tx pgx.Tx) error {
		return work(tx)
	})
}

// mapConflict turns a unique violation (SQLSTATE 23505) into a conflict.
func mapConflict(err error, message string) error {
	var failure *pgconn.PgError
	if errors.As(err, &failure) && failure.Code == "23505" {
		return &Error{Code: CodeConflict, Message: message}
	}

	return err
}

func bumpGeneration(ctx context.Context, db database.Queryer, now time.Time) (int64, error) {
	var generation int64
	err := db.QueryRow(ctx,
		`update space_registry_metadata
     set generation = generation + 1, updated_at = $1
     where id = 1 returning generation`,
		now,
	).Scan(&generation)
	if errors.Is(err, pgx.ErrNoRows) {
		return 0, errMetadataMissing
	}

	return generation, err
}

func lockSpace(ctx context.Context, db database.Queryer, spaceID string, activeOnly bool) (int64, error) {
	statement := `select id from spaces where space_id = $1 for update`
	missing := "the Space does not exist"
	if activeOnly {
		statement = `select id from spaces where space_id = $1 and status = 'active' for update`
		missing = "the active Space does not exist"
	}

	var recordID int64
	err := db.QueryRow(ctx, statement, spaceID).Scan(&recordID)
	if errors.Is(err, pgx.ErrNoRows) {
		return 0, notFound(missing)
	}

	return recordID, err
}

// mutate is the skeleton of every Space-scoped mutation: one transaction, a
// lock on the Space row, one clock reading, the statements, then exactly one
// generation bump. It owns that skeleton so a mutation cannot forget the bump
// and leave the Edge snapshot stale. The credential kill switches pass
// anyStatus so a compromised token or key on a decommissioned Space can still
// be shut off.
func mutate[T any](
	ctx context.Context,
	registry *Postgres,
	spaceID string,
	anyStatus bool,
	work func(db database.Queryer, recordID int64, now time.Time) (T, error),
) (Mutation[T], error) {
	var mutation Mutation[T]
	err := registry.write(ctx, func(db database.Queryer) error {
		recordID, err := lockSpace(ctx, db, spaceID, !anyStatus)
		if err != nil {
			return err
		}

		now := registry.now()
		value, err := work(db, recordID, now)
		if err != nil {
			return err
		}

		generation, err := bumpGeneration(ctx, db, now)
		if err != nil {
			return err
		}
		mutation = Mutation[T]{Generation: generation, Value: value}

		return nil
	})
	if err != nil {
		return Mutation[T]{}, err
	}

	return mutation, nil
}

// WithTransaction runs work against one transaction and commits it when work
// returns nil. Inside a transaction it runs work in that transaction.
func (registry *Postgres) WithTransaction(ctx context.Context, work func(Transaction) error) error {
	if registry.tx != nil {
		return work(registry)
	}

	return database.Transact(ctx, registry.pool, database.ReadWrite, func(tx pgx.Tx) error {
		view := *registry
		view.tx = tx

		return work(&view)
	})
}

// loadSpaceRecords reads Space records in the order they were created. An
// empty spaceID reads every Space.
func loadSpaceRecords(ctx context.Context, db database.Queryer, spaceID string, activeOnly bool) ([]SpaceRecord, error) {
	statement := `select ` + spaceRecordColumns + ` from spaces s`
	arguments := []any{}
	switch {
	case spaceID != "" && activeOnly:
		statement += ` where s.status = 'active' and s.space_id = $1`
		arguments = append(arguments, spaceID)
	case spaceID != "":
		statement += ` where s.space_id = $1`
		arguments = append(arguments, spaceID)
	case activeOnly:
		statement += ` where s.status = 'active'`
	}
	statement += ` order by s.id`

	rows, err := db.Query(ctx, statement, arguments...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	records := []SpaceRecord{}
	for rows.Next() {
		var row spaceRow
		if err := rows.Scan(row.targets()...); err != nil {
			return nil, err
		}
		record, err := row.record()
		if err != nil {
			return nil, err
		}
		records = append(records, record)
	}

	return records, rows.Err()
}

func (registry *Postgres) loadOne(ctx context.Context, spaceID string, activeOnly bool) (*SpaceRecord, error) {
	var records []SpaceRecord
	err := registry.read(ctx, func(db database.Queryer) error {
		loaded, err := loadSpaceRecords(ctx, db, spaceID, activeOnly)
		records = loaded

		return err
	})
	if err != nil || len(records) == 0 {
		return nil, err
	}

	return &records[0], nil
}

// Space returns the record for a Space of any status, nil for an unknown identifier.
func (registry *Postgres) Space(ctx context.Context, spaceID string) (*SpaceRecord, error) {
	return registry.loadOne(ctx, spaceID, false)
}

// ActiveSpacePolicy returns the policy of an active Space, nil when there is none.
func (registry *Postgres) ActiveSpacePolicy(ctx context.Context, spaceID string) (*protocol.SpacePolicy, error) {
	record, err := registry.loadOne(ctx, spaceID, true)
	if err != nil || record == nil {
		return nil, err
	}

	return &record.Policy, nil
}

// ListSpaces returns every Space, oldest first.
func (registry *Postgres) ListSpaces(ctx context.Context) ([]SpaceRecord, error) {
	var records []SpaceRecord
	err := registry.read(ctx, func(db database.Queryer) error {
		loaded, err := loadSpaceRecords(ctx, db, "", false)
		records = loaded

		return err
	})

	return records, err
}

// credentialScope is the additional-data scope of a sealed resolver
// credential: the row and its access key ID, so neither can be swapped.
func credentialScope(resolverID string, accessKeyID string) string {
	return "resolver:" + resolverID + ":" + accessKeyID
}

// openResolverCredential opens one sealed resolver credential.
func (registry *Postgres) openResolverCredential(spaceID string, resolverID string, stored *sealedCredential) (ResolverCredential, error) {
	sealer, err := registry.encryption()
	if err != nil {
		return ResolverCredential{}, err
	}

	secret, err := sealer.OpenSecret(spaceID, credentialScope(resolverID, stored.accessKeyID), stored.sealed)
	if err != nil {
		return ResolverCredential{}, err
	}

	return ResolverCredential{AccessKeyID: stored.accessKeyID, SecretAccessKey: string(secret)}, nil
}

// ActiveResolverRead returns the active policy and the credential of the named
// resolver from one statement, nil when the active Space does not exist. An
// envelope that will not open, or a registry without encryption, is reported as
// unreadable, so the resolution that needs it fails as a separate credential
// read would have.
func (registry *Postgres) ActiveResolverRead(ctx context.Context, spaceID string, resolverID string) (*ResolverRead, error) {
	var row spaceRow
	var credential []byte
	found := true
	err := registry.read(ctx, func(db database.Queryer) error {
		err := db.QueryRow(ctx,
			`select `+spaceRecordColumns+`,
         (select `+sealedResolverCredentialJSON+` from space_resolvers c
          where c.space_id = s.id and c.resolver_id = $2 and c.sealed_credential is not null)
           as credential
       from spaces s where s.space_id = $1 and s.status = 'active'`,
			spaceID, resolverID,
		).Scan(append(row.targets(), &credential)...)
		if errors.Is(err, pgx.ErrNoRows) {
			found = false

			return nil
		}

		return err
	})
	if err != nil || !found {
		return nil, err
	}

	stored, err := decodeSealedCredential(credential)
	if err != nil {
		return nil, err
	}
	policy, err := row.policy()
	if err != nil {
		return nil, err
	}

	read := &ResolverRead{Policy: policy, Credential: CredentialRead{Outcome: CredentialAbsent}}
	if stored != nil {
		opened, err := registry.openResolverCredential(spaceID, resolverID, stored)
		if err != nil {
			read.Credential = CredentialRead{Outcome: CredentialUnreadable}
		} else {
			read.Credential = CredentialRead{Outcome: CredentialOpened, Credential: opened}
		}
	}

	return read, nil
}

// Generation reads the registry's write counter.
func (registry *Postgres) Generation(ctx context.Context) (Generation, error) {
	var generation Generation
	err := registry.read(ctx, func(db database.Queryer) error {
		err := db.QueryRow(ctx,
			`select generation, updated_at from space_registry_metadata where id = 1`,
		).Scan(&generation.Generation, &generation.UpdatedAt)
		if errors.Is(err, pgx.ErrNoRows) {
			return errMetadataMissing
		}

		return err
	})
	generation.UpdatedAt = generation.UpdatedAt.UTC()

	return generation, err
}

// openSealedKeys opens one Space's sealed Capability Keys. An undecryptable
// row is excluded and counted rather than failed: capabilities signed with that
// key fail verification, which is the same outcome as excluding it, without
// failing every other key on the Space. Encryption being unconfigured is a
// different fault, which the caller resolves before reaching here so that it
// stays fail-closed.
func openSealedKeys(sealer *Sealer, spaceID string, rows []sealedKeyRow) (CapabilityKeys, int) {
	keys := make(CapabilityKeys, 0, len(rows))
	undecryptable := 0
	for _, row := range rows {
		key, err := sealer.Open(spaceID, row.keyID, row.sealed)
		if err != nil {
			undecryptable++

			continue
		}
		keys = append(keys, CapabilityKey{KeyID: row.keyID, Key: key})
	}

	return keys, undecryptable
}

// openCapabilityKeys opens the accepted keys one per-Space read returned.
func (registry *Postgres) openCapabilityKeys(spaceID string, encoded []byte) (CapabilityKeys, error) {
	rows, err := decodeSealedKeyRows(encoded)
	if err != nil {
		return nil, err
	}
	sealer, err := registry.encryption()
	if err != nil {
		return nil, err
	}

	keys, undecryptable := openSealedKeys(sealer, spaceID, rows)
	if undecryptable > 0 {
		registry.report(ScopeSpaceAuthorization, undecryptable)
	}

	return keys, nil
}

// SpaceAuthorization returns policy and accepted Capability Keys for a Space of
// any status, nil for an unknown identifier.
func (registry *Postgres) SpaceAuthorization(ctx context.Context, spaceID string) (*Authorization, error) {
	var row spaceRow
	var sealedKeys []byte
	found := true
	err := registry.read(ctx, func(db database.Queryer) error {
		err := db.QueryRow(ctx,
			`select `+spaceRecordColumns+`, `+sealedCapabilityKeysColumn+`
       from spaces s where s.space_id = $1`,
			spaceID,
		).Scan(append(row.targets(), &sealedKeys)...)
		if errors.Is(err, pgx.ErrNoRows) {
			found = false

			return nil
		}

		return err
	})
	if err != nil || !found {
		return nil, err
	}

	policy, err := row.policy()
	if err != nil {
		return nil, err
	}
	keys, err := registry.openCapabilityKeys(spaceID, sealedKeys)
	if err != nil {
		return nil, err
	}

	return &Authorization{Policy: policy, CapabilityKeys: keys}, nil
}

// authorizationRead is an application request's read: the active Space and the
// one live token whose hash matched, if any.
type authorizationRead struct {
	space           spaceRow
	sealedKeys      []byte
	tokenID         *int64
	tokenLastUsedAt *time.Time
}

// authorizationRow is the one statement behind both authorizations: the active
// Space and the live token whose hash matched, left-joined so a Space without
// that token still comes back and missing stays distinguishable from unauthorized.
func (registry *Postgres) authorizationRow(ctx context.Context, request SpaceRequest, withKeys bool) (*authorizationRead, error) {
	var tokenHash *string
	if request.HasToken && IsWellFormedAPIToken(request.Token) {
		hash := APITokenHash(request.Token)
		tokenHash = &hash
	}

	read := &authorizationRead{}
	columns := ""
	targets := read.space.targets()
	if withKeys {
		columns = `, ` + sealedCapabilityKeysColumn
		targets = append(targets, &read.sealedKeys)
	}
	targets = append(targets, &read.tokenID, &read.tokenLastUsedAt)

	found := true
	err := registry.read(ctx, func(db database.Queryer) error {
		// The unique index on token_hash makes the equality filter authoritative:
		// at most one row can match, so the join cannot multiply the Space row.
		err := db.QueryRow(ctx,
			`select `+spaceRecordColumns+columns+`,
         tokens.id as token_id, tokens.last_used_at as token_last_used_at
       from spaces s
       left join space_api_tokens tokens
         on tokens.space_id = s.id and tokens.token_hash = $2 and tokens.revoked_at is null
       where s.space_id = $1 and s.status = 'active'`,
			request.SpaceID, tokenHash,
		).Scan(targets...)
		if errors.Is(err, pgx.ErrNoRows) {
			found = false

			return nil
		}

		return err
	})
	if err != nil || !found {
		return nil, err
	}

	return read, nil
}

// recordTokenUse writes an API token's last use. Usage metadata is advisory:
// it is written off the response path, and only when the stored value is older
// than the one-minute resolution, so a client polling every few seconds does
// not write on every request. The guard is repeated in the statement so
// concurrent requests write at most once.
func (registry *Postgres) recordTokenUse(ctx context.Context, tokenID int64, lastUsedAt *time.Time) {
	now := registry.now()
	if !apiTokenUseIsStale(lastUsedAt, now) {
		return
	}

	const statement = `update space_api_tokens set last_used_at = $2
         where id = $1 and revoked_at is null and (last_used_at is null or last_used_at <= $3)`
	threshold := now.Add(-APITokenUseResolution)

	if registry.tx != nil {
		// A transaction's connection carries one statement at a time, so the
		// write cannot leave the caller's path here.
		_, _ = registry.tx.Exec(ctx, statement, tokenID, now, threshold)

		return
	}

	registry.shared.usageWrites.Go(func() {
		// The request that used the token is answered by now; its context ending
		// must not cancel the write.
		writeContext, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
		defer cancel()

		_, _ = registry.pool.Exec(writeContext, statement, tokenID, now, threshold)
	})
}

// AuthorizeSpaceRequest authorizes an application request. The grant carries no
// Capability Keys and is nil unless access is authorized.
func (registry *Postgres) AuthorizeSpaceRequest(ctx context.Context, request SpaceRequest) (Access, *Grant, error) {
	read, err := registry.authorizationRow(ctx, request, false)
	if err != nil {
		return AccessMissing, nil, err
	}
	if read == nil {
		return AccessMissing, nil, nil
	}
	if read.tokenID == nil {
		return AccessUnauthorized, nil, nil
	}

	policy, err := read.space.policy()
	if err != nil {
		return AccessMissing, nil, err
	}
	registry.recordTokenUse(ctx, *read.tokenID, read.tokenLastUsedAt)

	return AccessAuthorized, &Grant{Policy: policy}, nil
}

// AuthorizeSpaceRequestWithKeys is the same answer with the Space's accepted
// Capability Keys opened.
func (registry *Postgres) AuthorizeSpaceRequestWithKeys(ctx context.Context, request SpaceRequest) (Access, *Authorization, error) {
	read, err := registry.authorizationRow(ctx, request, true)
	if err != nil {
		return AccessMissing, nil, err
	}
	if read == nil {
		return AccessMissing, nil, nil
	}
	if read.tokenID == nil {
		return AccessUnauthorized, nil, nil
	}

	policy, err := read.space.policy()
	if err != nil {
		return AccessMissing, nil, err
	}
	keys, err := registry.openCapabilityKeys(request.SpaceID, read.sealedKeys)
	if err != nil {
		return AccessMissing, nil, err
	}
	registry.recordTokenUse(ctx, *read.tokenID, read.tokenLastUsedAt)

	return AccessAuthorized, &Authorization{Policy: policy, CapabilityKeys: keys}, nil
}

// readEdgeSnapshot reads the whole snapshot in one statement: the generation
// and every active Space with its policy and sealed keys, so generation,
// policies, and keys come from one snapshot without an enclosing transaction.
func (registry *Postgres) readEdgeSnapshot(ctx context.Context, sealer *Sealer) (*EdgeSnapshot, error) {
	snapshot := &EdgeSnapshot{Spaces: []protocol.SpacePolicy{}, CapabilityKeys: map[string]CapabilityKeys{}}
	var encodedSpaces []byte
	err := registry.read(ctx, func(db database.Queryer) error {
		err := db.QueryRow(ctx,
			`select m.generation, m.updated_at,
         (select coalesce(json_agg(`+spacePolicyWithKeysJSON+` order by s.id), '[]')
          from spaces s where s.status = 'active') as spaces
       from space_registry_metadata m where m.id = 1`,
		).Scan(&snapshot.Generation, &snapshot.RegistryUpdatedAt, &encodedSpaces)
		if errors.Is(err, pgx.ErrNoRows) {
			return errMetadataMissing
		}

		return err
	})
	if err != nil {
		return nil, err
	}
	snapshot.RegistryUpdatedAt = snapshot.RegistryUpdatedAt.UTC()

	decoded, err := schema.Decode(encodedSpaces)
	if err != nil {
		return nil, errRowShape
	}
	spaces, err := itemsOf(decoded)
	if err != nil {
		return nil, err
	}

	undecryptable := 0
	for _, space := range spaces {
		rows, err := sealedKeyRows(space.Field("capability_keys"))
		if err != nil {
			return nil, err
		}
		policy, err := policyFromRow(space)
		if err != nil {
			return nil, err
		}

		keys, excluded := openSealedKeys(sealer, policy.ID, rows)
		snapshot.Spaces = append(snapshot.Spaces, policy)
		snapshot.CapabilityKeys[policy.ID] = keys
		undecryptable += excluded
	}
	if undecryptable > 0 {
		registry.report(ScopeEdgeSnapshot, undecryptable)
	}

	return snapshot, nil
}

// snapshotBuildTimeout bounds a rebuild that outlives the request that started it.
const snapshotBuildTimeout = 15 * time.Second

// LoadEdgeSnapshot returns every active Space with its policy and accepted
// keys. The returned snapshot is shared between callers and must not be modified.
//
// Outside a caller-owned transaction the snapshot is memoized by registry
// generation. Every registry write bumps the generation in its own
// transaction, so a matching generation proves the memo is exactly what a fresh
// read would return, and a request costs one generation read (ADR 0033).
// Requests that observed the same generation share one rebuild; the rebuild
// reads after they observed it, so it is never older.
func (registry *Postgres) LoadEdgeSnapshot(ctx context.Context) (*EdgeSnapshot, error) {
	sealer, err := registry.encryption()
	if err != nil {
		return nil, err
	}
	if registry.tx != nil {
		return registry.readEdgeSnapshot(ctx, sealer)
	}

	current, err := registry.Generation(ctx)
	if err != nil {
		return nil, err
	}

	state := registry.shared
	state.mutex.Lock()
	if state.memo != nil && state.memo.Generation == current.Generation {
		memo := state.memo
		state.mutex.Unlock()

		return memo, nil
	}

	build := state.build
	leader := build == nil || build.generation != current.Generation
	if leader {
		build = &snapshotBuild{generation: current.Generation, done: make(chan struct{})}
		state.build = build
	}
	state.mutex.Unlock()

	if !leader {
		select {
		case <-build.done:
			return build.snapshot, build.err
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}

	// The requests sharing this rebuild must not fail because the one that
	// started it went away.
	buildContext, cancel := context.WithTimeout(context.WithoutCancel(ctx), snapshotBuildTimeout)
	defer cancel()
	// The rebuild is retired however it ends. If it panicked, the requests
	// waiting on it are answered with an error instead of waiting for a
	// rebuild that will never finish, and the next request starts another.
	build.err = errSnapshotBuildAbandoned
	defer func() {
		state.mutex.Lock()
		if build.err == nil {
			state.memo = build.snapshot
		}
		if state.build == build {
			state.build = nil
		}
		state.mutex.Unlock()
		close(build.done)
	}()
	build.snapshot, build.err = registry.readEdgeSnapshot(buildContext, sealer)

	return build.snapshot, build.err
}

// sealedColumns is a credential as it is written: sealed, so a carry-over never opens it.
type sealedColumns struct {
	accessKeyID string
	sealed      Sealed
	updatedAt   time.Time
}

// sealSupplied seals every supplied credential under its resolver scope; it
// needs the registry encryption key.
func (registry *Postgres) sealSupplied(spaceID string, supplied []ResolverCredentialInput, now time.Time) (map[string]sealedColumns, error) {
	sealed := map[string]sealedColumns{}
	if len(supplied) == 0 {
		return sealed, nil
	}

	sealer, err := registry.encryption()
	if err != nil {
		return nil, err
	}
	for _, input := range supplied {
		envelope, err := sealer.SealSecret(spaceID, credentialScope(input.ResolverID, input.AccessKeyID), []byte(input.SecretAccessKey))
		if err != nil {
			return nil, err
		}
		sealed[input.ResolverID] = sealedColumns{accessKeyID: input.AccessKeyID, sealed: envelope, updatedAt: now}
	}

	return sealed, nil
}

func insertPolicyChildren(
	ctx context.Context,
	db database.Queryer,
	recordID int64,
	policy protocol.SpacePolicy,
	credentials map[string]sealedColumns,
) error {
	for _, rule := range policy.AllowedSourceOrigins {
		if _, err := db.Exec(ctx,
			`insert into space_source_origins (space_id, origin, path_prefix) values ($1, $2, $3)`,
			recordID, rule.Origin, protocol.NormalizeSourceOriginPathPrefix(rule.PathPrefix),
		); err != nil {
			return err
		}
	}

	for _, resolver := range policy.Resolvers {
		config, err := resolverConfig(resolver)
		if err != nil {
			return err
		}

		credential, hasCredential := credentials[resolver.ID]
		if resolver.Type != protocol.ResolverS3 || !hasCredential {
			if _, err := db.Exec(ctx,
				`insert into space_resolvers (space_id, resolver_id, resolver_type, config)
         values ($1, $2, $3, $4)`,
				recordID, resolver.ID, string(resolver.Type), config,
			); err != nil {
				return err
			}

			continue
		}

		if _, err := db.Exec(ctx,
			`insert into space_resolvers
        (space_id, resolver_id, resolver_type, config, credential_access_key_id,
         sealed_credential_nonce, sealed_credential, credential_updated_at)
       values ($1, $2, $3, $4, $5, $6, $7, $8)`,
			recordID, resolver.ID, string(resolver.Type), config, credential.accessKeyID,
			credential.sealed.Nonce, credential.sealed.Ciphertext, credential.updatedAt,
		); err != nil {
			return err
		}
	}

	return nil
}

func qualityColumn(qualities []int) []int32 {
	column := make([]int32, len(qualities))
	for index, quality := range qualities {
		column[index] = int32(quality)
	}

	return column
}

// CreateSpace stores a new Space. The policy is validated again here.
func (registry *Postgres) CreateSpace(
	ctx context.Context,
	policy protocol.SpacePolicy,
	credentials []ResolverCredentialInput,
) (Mutation[SpaceRecord], error) {
	parsed, err := policy.Revalidate()
	if err != nil {
		return Mutation[SpaceRecord]{}, err
	}
	if err := rejectRetiredResolvers(parsed); err != nil {
		return Mutation[SpaceRecord]{}, err
	}

	var mutation Mutation[SpaceRecord]
	err = registry.write(ctx, func(db database.Queryer) error {
		now := registry.now()

		var recordID int64
		if err := db.QueryRow(ctx,
			`insert into spaces
            (space_id, route_class, status, qualities, default_quality, created_at, updated_at)
           values ($1, $2, 'active', $3, $4, $5, $5) returning id`,
			parsed.ID, string(parsed.RouteClass), qualityColumn(parsed.Qualities), int32(parsed.DefaultQuality), now,
		).Scan(&recordID); err != nil {
			return err
		}

		plan, err := planResolverCredentials(parsed, credentials, nil)
		if err != nil {
			return err
		}
		sealed, err := registry.sealSupplied(parsed.ID, plan.supplied, now)
		if err != nil {
			return err
		}
		if err := insertPolicyChildren(ctx, db, recordID, parsed, sealed); err != nil {
			return err
		}

		generation, err := bumpGeneration(ctx, db, now)
		if err != nil {
			return err
		}
		mutation = Mutation[SpaceRecord]{
			Generation: generation,
			Value:      SpaceRecord{Policy: parsed, Status: StatusActive, CreatedAt: now, UpdatedAt: now},
		}

		return nil
	})
	if err != nil {
		return Mutation[SpaceRecord]{}, mapConflict(err, "the Space public identifier is already reserved")
	}

	return mutation, nil
}

func loadLocked(ctx context.Context, db database.Queryer, spaceID string) (SpaceRecord, error) {
	records, err := loadSpaceRecords(ctx, db, spaceID, false)
	if err != nil {
		return SpaceRecord{}, err
	}
	if len(records) == 0 {
		return SpaceRecord{}, errLockedSpaceGone
	}

	return records[0], nil
}

// writePolicy is the one policy write: every child row is replaced, and each
// s3 resolver keeps its sealed credential unless the caller supplied a new one.
// Kept envelopes are copied as stored, never opened, so one unreadable secret
// cannot block edits to the rest of the Space.
func (registry *Postgres) writePolicy(
	ctx context.Context,
	db database.Queryer,
	recordID int64,
	stored SpaceRecord,
	policy protocol.SpacePolicy,
	supplied []ResolverCredentialInput,
	now time.Time,
) (SpaceRecord, error) {
	if err := rejectRetiredResolvers(policy); err != nil {
		return SpaceRecord{}, err
	}

	rows, err := db.Query(ctx,
		`select `+resolverCredentialColumns+` from space_resolvers
       where space_id = $1 and sealed_credential is not null`,
		recordID,
	)
	if err != nil {
		return SpaceRecord{}, err
	}

	sealedByID := map[string]sealedColumns{}
	existing := map[string]struct{}{}
	for rows.Next() {
		var resolverID string
		var columns sealedColumns
		if err := rows.Scan(&resolverID, &columns.accessKeyID, &columns.sealed.Nonce, &columns.sealed.Ciphertext, &columns.updatedAt); err != nil {
			rows.Close()

			return SpaceRecord{}, err
		}
		sealedByID[resolverID] = columns
		existing[resolverID] = struct{}{}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return SpaceRecord{}, err
	}

	plan, err := planResolverCredentials(policy, supplied, existing)
	if err != nil {
		return SpaceRecord{}, err
	}
	credentials, err := registry.sealSupplied(policy.ID, plan.supplied, now)
	if err != nil {
		return SpaceRecord{}, err
	}
	for _, resolverID := range plan.kept {
		credentials[resolverID] = sealedByID[resolverID]
	}

	if _, err := db.Exec(ctx,
		`update spaces set qualities = $2, default_quality = $3, updated_at = $4 where id = $1`,
		recordID, qualityColumn(policy.Qualities), int32(policy.DefaultQuality), now,
	); err != nil {
		return SpaceRecord{}, err
	}
	if _, err := db.Exec(ctx, `delete from space_source_origins where space_id = $1`, recordID); err != nil {
		return SpaceRecord{}, err
	}
	if _, err := db.Exec(ctx, `delete from space_resolvers where space_id = $1`, recordID); err != nil {
		return SpaceRecord{}, err
	}
	if err := insertPolicyChildren(ctx, db, recordID, policy, credentials); err != nil {
		return SpaceRecord{}, err
	}

	stored.Policy = policy
	stored.UpdatedAt = now

	return stored, nil
}

// EditSpace replaces the editable part of an active Space's policy.
func (registry *Postgres) EditSpace(ctx context.Context, spaceID string, update PolicyUpdate) (Mutation[SpaceRecord], error) {
	return mutate(ctx, registry, spaceID, false, func(db database.Queryer, recordID int64, now time.Time) (SpaceRecord, error) {
		stored, err := loadLocked(ctx, db, spaceID)
		if err != nil {
			return SpaceRecord{}, err
		}

		resolvers := stored.Policy.Resolvers
		if update.Resolvers != nil {
			resolvers = *update.Resolvers
		}
		policy, err := protocol.SpacePolicy{
			ID:                   stored.Policy.ID,
			RouteClass:           stored.Policy.RouteClass,
			Qualities:            update.Qualities,
			DefaultQuality:       update.DefaultQuality,
			AllowedSourceOrigins: update.AllowedSourceOrigins,
			Resolvers:            resolvers,
		}.Revalidate()
		if err != nil {
			return SpaceRecord{}, err
		}

		return registry.writePolicy(ctx, db, recordID, stored, policy, update.ResolverCredentials, now)
	})
}

// EditResolver adds, replaces, or removes one resolver under the Space lock, so
// two operators editing different resolvers cannot overwrite each other.
func (registry *Postgres) EditResolver(ctx context.Context, spaceID string, change ResolverChange) (Mutation[SpaceRecord], error) {
	return mutate(ctx, registry, spaceID, false, func(db database.Queryer, recordID int64, now time.Time) (SpaceRecord, error) {
		stored, err := loadLocked(ctx, db, spaceID)
		if err != nil {
			return SpaceRecord{}, err
		}

		resolvers, err := applyResolverChange(stored.Policy, change)
		if err != nil {
			return SpaceRecord{}, err
		}
		edited := stored.Policy
		edited.Resolvers = resolvers
		policy, err := edited.Revalidate()
		if err != nil {
			return SpaceRecord{}, err
		}

		supplied := []ResolverCredentialInput{}
		if change.Credential != nil {
			supplied = append(supplied, *change.Credential)
		}

		return registry.writePolicy(ctx, db, recordID, stored, policy, supplied, now)
	})
}

// DecommissionSpace takes an active Space out of service. Its rows stay.
func (registry *Postgres) DecommissionSpace(ctx context.Context, spaceID string) (Mutation[SpaceRecord], error) {
	return mutate(ctx, registry, spaceID, false, func(db database.Queryer, recordID int64, now time.Time) (SpaceRecord, error) {
		stored, err := loadLocked(ctx, db, spaceID)
		if err != nil {
			return SpaceRecord{}, err
		}

		if _, err := db.Exec(ctx,
			`update spaces set status = 'decommissioned', decommissioned_at = $2, updated_at = $2
         where id = $1`,
			recordID, now,
		); err != nil {
			return SpaceRecord{}, err
		}

		stored.Status = StatusDecommissioned
		stored.DecommissionedAt = &now
		stored.UpdatedAt = now

		return stored, nil
	})
}

func scanAPIToken(row pgx.Row) (APITokenSummary, error) {
	var summary APITokenSummary
	if err := row.Scan(&summary.ID, &summary.Label, &summary.DisplayPrefix, &summary.CreatedAt, &summary.LastUsedAt, &summary.RevokedAt); err != nil {
		return APITokenSummary{}, err
	}
	summary.CreatedAt = summary.CreatedAt.UTC()
	summary.LastUsedAt = utc(summary.LastUsedAt)
	summary.RevokedAt = utc(summary.RevokedAt)

	return summary, nil
}

func scanCapabilityKey(row pgx.Row) (CapabilityKeySummary, error) {
	var summary CapabilityKeySummary
	if err := row.Scan(&summary.ID, &summary.KeyID, &summary.AcceptedAt, &summary.DisabledAt); err != nil {
		return CapabilityKeySummary{}, err
	}
	summary.AcceptedAt = summary.AcceptedAt.UTC()
	summary.DisabledAt = utc(summary.DisabledAt)

	return summary, nil
}

// maxLabelLength is the longest API token label, in UTF-16 code units.
const maxLabelLength = 128

// IssueAPIToken stores a token for an active Space: the supplied one when it is
// not nil, a generated one otherwise. The label is stored trimmed.
func (registry *Postgres) IssueAPIToken(ctx context.Context, spaceID string, label string, supplied *string) (Mutation[IssuedAPIToken], error) {
	mutation, err := mutate(ctx, registry, spaceID, false, func(db database.Queryer, recordID int64, now time.Time) (IssuedAPIToken, error) {
		trimmed := trimLabel(label)
		if trimmed == "" || schema.Length(label) > maxLabelLength {
			return IssuedAPIToken{}, invalid("an API token label is required")
		}

		var token string
		if supplied != nil {
			if err := validateAPIToken(*supplied); err != nil {
				return IssuedAPIToken{}, err
			}
			token = *supplied
		} else {
			generated, err := createAPIToken(registry.random)
			if err != nil {
				return IssuedAPIToken{}, err
			}
			token = generated
		}

		summary, err := scanAPIToken(db.QueryRow(ctx,
			`insert into space_api_tokens
            (space_id, label, token_hash, display_prefix, created_at)
           values ($1, $2, $3, $4, $5)
           returning `+apiTokenColumns,
			recordID, trimmed, APITokenHash(token), apiTokenDisplayPrefix(token), now,
		))
		if err != nil {
			return IssuedAPIToken{}, err
		}

		return IssuedAPIToken{APITokenSummary: summary, Token: token}, nil
	})
	if err != nil {
		return Mutation[IssuedAPIToken]{}, mapConflict(err, "the API token already exists")
	}

	return mutation, nil
}

// VerifyAPIToken reports whether the token is live on the active Space.
func (registry *Postgres) VerifyAPIToken(ctx context.Context, spaceID string, token string) (bool, error) {
	if !IsWellFormedAPIToken(token) {
		return false, nil
	}

	var tokenID int64
	var lastUsedAt *time.Time
	found := true
	err := registry.read(ctx, func(db database.Queryer) error {
		// The unique index on token_hash makes the equality filter authoritative:
		// at most one row can match, so a returned row is the verification.
		err := db.QueryRow(ctx,
			`select tokens.id, tokens.last_used_at
       from space_api_tokens tokens
       join spaces on spaces.id = tokens.space_id
       where spaces.space_id = $1 and spaces.status = 'active'
         and tokens.token_hash = $2 and tokens.revoked_at is null`,
			spaceID, APITokenHash(token),
		).Scan(&tokenID, &lastUsedAt)
		if errors.Is(err, pgx.ErrNoRows) {
			found = false

			return nil
		}

		return err
	})
	if err != nil || !found {
		return false, err
	}
	registry.recordTokenUse(ctx, tokenID, lastUsedAt)

	return true, nil
}

// spaceChildren reads the row of a Space of any status with one aggregated
// child column, so an admin listing proves the Space exists in the statement
// that lists it.
func (registry *Postgres) spaceChildren(ctx context.Context, spaceID string, column string) ([]schema.Value, error) {
	var encoded []byte
	err := registry.read(ctx, func(db database.Queryer) error {
		err := db.QueryRow(ctx, `select `+column+` from spaces s where s.space_id = $1`, spaceID).Scan(&encoded)
		if errors.Is(err, pgx.ErrNoRows) {
			return notFound("the Space does not exist")
		}

		return err
	})
	if err != nil {
		return nil, err
	}

	decoded, err := schema.Decode(encoded)
	if err != nil {
		return nil, errRowShape
	}

	return itemsOf(decoded)
}

// ListAPITokens returns the audit records of a Space's tokens, oldest first.
func (registry *Postgres) ListAPITokens(ctx context.Context, spaceID string) ([]APITokenSummary, error) {
	items, err := registry.spaceChildren(ctx, spaceID,
		`(select coalesce(json_agg(json_build_object('id', t.id, 'label', t.label,
          'display_prefix', t.display_prefix, 'created_at', t.created_at,
          'last_used_at', t.last_used_at, 'revoked_at', t.revoked_at) order by t.id), '[]')
        from space_api_tokens t where t.space_id = s.id) as tokens`,
	)
	if err != nil {
		return nil, err
	}

	tokens := make([]APITokenSummary, 0, len(items))
	for _, item := range items {
		var summary APITokenSummary
		if summary.ID, err = integerOf(item.Field("id")); err != nil {
			return nil, err
		}
		if summary.Label, err = textOf(item.Field("label")); err != nil {
			return nil, err
		}
		if summary.DisplayPrefix, err = textOf(item.Field("display_prefix")); err != nil {
			return nil, err
		}
		if summary.CreatedAt, err = jsonTimestamp(item.Field("created_at")); err != nil {
			return nil, err
		}
		if summary.LastUsedAt, err = optionalJSONTimestamp(item.Field("last_used_at")); err != nil {
			return nil, err
		}
		if summary.RevokedAt, err = optionalJSONTimestamp(item.Field("revoked_at")); err != nil {
			return nil, err
		}
		tokens = append(tokens, summary)
	}

	return tokens, nil
}

// RevokeAPIToken revokes a token on a Space of any status. Revoking twice keeps
// the first revocation time.
func (registry *Postgres) RevokeAPIToken(ctx context.Context, spaceID string, tokenID int64) (Mutation[APITokenSummary], error) {
	return mutate(ctx, registry, spaceID, true, func(db database.Queryer, recordID int64, now time.Time) (APITokenSummary, error) {
		summary, err := scanAPIToken(db.QueryRow(ctx,
			`update space_api_tokens set revoked_at = coalesce(revoked_at, $3)
         where id = $1 and space_id = $2
         returning `+apiTokenColumns,
			tokenID, recordID, now,
		))
		if errors.Is(err, pgx.ErrNoRows) {
			return APITokenSummary{}, notFound("the API token does not exist")
		}

		return summary, err
	})
}

// AddCapabilityKey stores a key for an active Space: the supplied one when it
// is not nil, a generated one otherwise.
func (registry *Postgres) AddCapabilityKey(ctx context.Context, spaceID string, keyID string, supplied []byte) (Mutation[IssuedCapabilityKey], error) {
	mutation, err := mutate(ctx, registry, spaceID, false, func(db database.Queryer, recordID int64, now time.Time) (IssuedCapabilityKey, error) {
		if err := validateCapabilityKeyID(keyID); err != nil {
			return IssuedCapabilityKey{}, err
		}
		sealer, err := registry.encryption()
		if err != nil {
			return IssuedCapabilityKey{}, err
		}

		key := supplied
		if key == nil {
			generated, err := randomBytes(registry.random, capabilityKeyBytes)
			if err != nil {
				return IssuedCapabilityKey{}, err
			}
			key = generated
		}
		encoded, err := encodeCapabilityKey(key)
		if err != nil {
			return IssuedCapabilityKey{}, err
		}
		sealed, err := sealer.Seal(spaceID, keyID, key)
		if err != nil {
			return IssuedCapabilityKey{}, err
		}

		summary, err := scanCapabilityKey(db.QueryRow(ctx,
			`insert into space_capability_keys
            (space_id, key_id, sealed_nonce, sealed_key, accepted_at)
           values ($1, $2, $3, $4, $5)
           returning `+capabilityKeyColumns,
			recordID, keyID, sealed.Nonce, sealed.Ciphertext, now,
		))
		if err != nil {
			return IssuedCapabilityKey{}, err
		}

		return IssuedCapabilityKey{CapabilityKeySummary: summary, Key: encoded}, nil
	})
	if err != nil {
		return Mutation[IssuedCapabilityKey]{}, mapConflict(err, "the Capability Key identifier already exists")
	}

	return mutation, nil
}

// ListResolverCredentials returns what the admin surface may show about a
// Space's stored credentials: never a secret.
func (registry *Postgres) ListResolverCredentials(ctx context.Context, spaceID string) ([]ResolverCredentialSummary, error) {
	items, err := registry.spaceChildren(ctx, spaceID,
		`(select coalesce(json_agg(json_build_object('resolver_id', c.resolver_id,
          'access_key_id', c.credential_access_key_id, 'updated_at', c.credential_updated_at)
          order by c.id), '[]')
        from space_resolvers c where c.space_id = s.id and c.sealed_credential is not null)
        as credentials`,
	)
	if err != nil {
		return nil, err
	}

	credentials := make([]ResolverCredentialSummary, 0, len(items))
	for _, item := range items {
		var summary ResolverCredentialSummary
		if summary.ResolverID, err = textOf(item.Field("resolver_id")); err != nil {
			return nil, err
		}
		if summary.AccessKeyID, err = textOf(item.Field("access_key_id")); err != nil {
			return nil, err
		}
		if summary.UpdatedAt, err = jsonTimestamp(item.Field("updated_at")); err != nil {
			return nil, err
		}
		credentials = append(credentials, summary)
	}

	return credentials, nil
}

// ResolverCredential opens the credential of one s3 resolver on a Space of any
// status, so a claim accepted before decommissioning can still presign
// (ADR 0022). It returns nil when the resolver stores none, and an error when
// the stored envelope will not open.
func (registry *Postgres) ResolverCredential(ctx context.Context, spaceID string, resolverID string) (*ResolverCredential, error) {
	var encoded []byte
	found := true
	err := registry.read(ctx, func(db database.Queryer) error {
		err := db.QueryRow(ctx,
			`select `+sealedResolverCredentialJSON+` as credential
       from space_resolvers c join spaces s on s.id = c.space_id
       where s.space_id = $1 and c.resolver_id = $2 and c.sealed_credential is not null`,
			spaceID, resolverID,
		).Scan(&encoded)
		if errors.Is(err, pgx.ErrNoRows) {
			found = false

			return nil
		}

		return err
	})
	if err != nil || !found {
		return nil, err
	}

	stored, err := decodeSealedCredential(encoded)
	if err != nil {
		return nil, err
	}
	if stored == nil {
		return nil, errRowShape
	}

	credential, err := registry.openResolverCredential(spaceID, resolverID, stored)
	if err != nil {
		return nil, err
	}

	return &credential, nil
}

// ListCapabilityKeys returns the audit records of a Space's keys, oldest first.
func (registry *Postgres) ListCapabilityKeys(ctx context.Context, spaceID string) ([]CapabilityKeySummary, error) {
	items, err := registry.spaceChildren(ctx, spaceID,
		`(select coalesce(json_agg(json_build_object('id', k.id, 'key_id', k.key_id,
          'accepted_at', k.accepted_at, 'disabled_at', k.disabled_at) order by k.id), '[]')
        from space_capability_keys k where k.space_id = s.id) as keys`,
	)
	if err != nil {
		return nil, err
	}

	keys := make([]CapabilityKeySummary, 0, len(items))
	for _, item := range items {
		var summary CapabilityKeySummary
		if summary.ID, err = integerOf(item.Field("id")); err != nil {
			return nil, err
		}
		if summary.KeyID, err = textOf(item.Field("key_id")); err != nil {
			return nil, err
		}
		if summary.AcceptedAt, err = jsonTimestamp(item.Field("accepted_at")); err != nil {
			return nil, err
		}
		if summary.DisabledAt, err = optionalJSONTimestamp(item.Field("disabled_at")); err != nil {
			return nil, err
		}
		keys = append(keys, summary)
	}

	return keys, nil
}

// DisableCapabilityKey stops accepting a key on a Space of any status.
// Disabling twice keeps the first time.
func (registry *Postgres) DisableCapabilityKey(ctx context.Context, spaceID string, keyID string) (Mutation[CapabilityKeySummary], error) {
	return mutate(ctx, registry, spaceID, true, func(db database.Queryer, recordID int64, now time.Time) (CapabilityKeySummary, error) {
		summary, err := scanCapabilityKey(db.QueryRow(ctx,
			`update space_capability_keys set disabled_at = coalesce(disabled_at, $3)
         where space_id = $1 and key_id = $2
         returning `+capabilityKeyColumns,
			recordID, keyID, now,
		))
		if errors.Is(err, pgx.ErrNoRows) {
			return CapabilityKeySummary{}, notFound("the Capability Key does not exist")
		}

		return summary, err
	})
}
