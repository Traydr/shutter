-- +goose Up

-- The schema Shutter Control had when goose took over its migrations. A later
-- change to the schema is a new numbered file beside this one, never an edit here.

CREATE TABLE preview_jobs (
    space_id text NOT NULL,
    source_id text NOT NULL,
    kind text NOT NULL,
    status text NOT NULL,
    source_capability text,
    execution_cycle integer DEFAULT 0 NOT NULL,
    attempt_number integer DEFAULT 0 NOT NULL,
    retry_deadline_at timestamp with time zone NOT NULL,
    next_attempt_at timestamp with time zone,
    processing_token text,
    lease_expires_at timestamp with time zone,
    heartbeat_at timestamp with time zone,
    master_key text,
    master_width integer,
    master_height integer,
    master_format text,
    object_etag text,
    failure_code text,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    updated_at timestamp with time zone DEFAULT now() NOT NULL,
    CONSTRAINT preview_jobs_space_id_source_id_kind_pk PRIMARY KEY (space_id, source_id, kind),
    CONSTRAINT preview_jobs_kind_check CHECK (kind IN ('video', 'pdf')),
    CONSTRAINT preview_jobs_status_check CHECK (status IN ('pending', 'processing', 'ready', 'failed')),
    CONSTRAINT preview_jobs_counter_check CHECK (execution_cycle >= 0 AND attempt_number >= 0)
);

CREATE INDEX preview_jobs_pending_idx ON preview_jobs USING btree (kind, next_attempt_at) WHERE status = 'pending';
CREATE INDEX preview_jobs_processing_idx ON preview_jobs USING btree (kind) WHERE status = 'processing';

CREATE TABLE spaces (
    id integer PRIMARY KEY GENERATED ALWAYS AS IDENTITY,
    space_id text NOT NULL,
    route_class text NOT NULL,
    status text DEFAULT 'active' NOT NULL,
    qualities integer[] NOT NULL,
    default_quality integer NOT NULL,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    updated_at timestamp with time zone DEFAULT now() NOT NULL,
    decommissioned_at timestamp with time zone,
    CONSTRAINT spaces_route_class_check CHECK (route_class IN ('public', 'private')),
    CONSTRAINT spaces_status_check CHECK (status IN ('active', 'decommissioned')),
    CONSTRAINT spaces_decommissioned_at_check CHECK ((status = 'active' AND decommissioned_at IS NULL)
        OR (status = 'decommissioned' AND decommissioned_at IS NOT NULL)),
    CONSTRAINT spaces_quality_policy_check CHECK (cardinality(qualities) > 0 AND default_quality = ANY (qualities))
);

CREATE UNIQUE INDEX spaces_space_id_unique ON spaces USING btree (space_id);

CREATE TABLE space_api_tokens (
    id integer PRIMARY KEY GENERATED ALWAYS AS IDENTITY,
    space_id integer NOT NULL,
    label text NOT NULL,
    token_hash text NOT NULL,
    display_prefix text NOT NULL,
    created_at timestamp with time zone DEFAULT now() NOT NULL,
    last_used_at timestamp with time zone,
    revoked_at timestamp with time zone,
    CONSTRAINT space_api_tokens_space_id_spaces_id_fk FOREIGN KEY (space_id) REFERENCES spaces (id) ON DELETE RESTRICT
);

CREATE UNIQUE INDEX space_api_tokens_hash_unique ON space_api_tokens USING btree (token_hash);

CREATE TABLE space_capability_keys (
    id integer PRIMARY KEY GENERATED ALWAYS AS IDENTITY,
    space_id integer NOT NULL,
    key_id text NOT NULL,
    sealed_nonce text NOT NULL,
    sealed_key text NOT NULL,
    accepted_at timestamp with time zone DEFAULT now() NOT NULL,
    disabled_at timestamp with time zone,
    CONSTRAINT space_capability_keys_space_id_spaces_id_fk FOREIGN KEY (space_id) REFERENCES spaces (id) ON DELETE RESTRICT
);

CREATE UNIQUE INDEX space_capability_keys_space_key_unique ON space_capability_keys USING btree (space_id, key_id);

CREATE TABLE space_resolvers (
    id integer PRIMARY KEY GENERATED ALWAYS AS IDENTITY,
    space_id integer NOT NULL,
    resolver_id text NOT NULL,
    resolver_type text NOT NULL,
    config jsonb NOT NULL,
    credential_access_key_id text,
    sealed_credential_nonce text,
    sealed_credential text,
    credential_updated_at timestamp with time zone,
    CONSTRAINT space_resolvers_space_id_spaces_id_fk FOREIGN KEY (space_id) REFERENCES spaces (id) ON DELETE RESTRICT,
    CONSTRAINT space_resolvers_type_check CHECK (resolver_type IN ('template', 's3')),
    CONSTRAINT space_resolvers_credential_check CHECK ((resolver_type = 's3') = (
        credential_access_key_id IS NOT NULL
        AND sealed_credential_nonce IS NOT NULL
        AND sealed_credential IS NOT NULL
        AND credential_updated_at IS NOT NULL))
);

CREATE UNIQUE INDEX space_resolvers_space_resolver_unique ON space_resolvers USING btree (space_id, resolver_id);

CREATE TABLE space_source_origins (
    id integer PRIMARY KEY GENERATED ALWAYS AS IDENTITY,
    space_id integer NOT NULL,
    origin text NOT NULL,
    path_prefix text NOT NULL,
    CONSTRAINT space_source_origins_space_id_spaces_id_fk FOREIGN KEY (space_id) REFERENCES spaces (id) ON DELETE RESTRICT
);

CREATE UNIQUE INDEX space_source_origins_rule_unique ON space_source_origins USING btree (space_id, origin, path_prefix);

-- One row, whose generation counts the changes to the registry.
CREATE TABLE space_registry_metadata (
    id integer PRIMARY KEY GENERATED ALWAYS AS IDENTITY,
    generation integer DEFAULT 0 NOT NULL,
    updated_at timestamp with time zone DEFAULT now() NOT NULL,
    CONSTRAINT space_registry_metadata_singleton_check CHECK (id = 1),
    CONSTRAINT space_registry_metadata_generation_check CHECK (generation >= 0)
);

INSERT INTO space_registry_metadata (generation) VALUES (0);

-- +goose StatementBegin
CREATE FUNCTION prevent_space_identity_change() RETURNS trigger AS $$
BEGIN
	IF NEW.space_id IS DISTINCT FROM OLD.space_id THEN
		RAISE EXCEPTION 'a Space public identifier is immutable';
	END IF;
	IF NEW.route_class IS DISTINCT FROM OLD.route_class THEN
		RAISE EXCEPTION 'a Space route class is immutable';
	END IF;
	RETURN NEW;
END;
$$ LANGUAGE plpgsql;
-- +goose StatementEnd

CREATE TRIGGER spaces_identity_immutable
    BEFORE UPDATE ON spaces
    FOR EACH ROW EXECUTE FUNCTION prevent_space_identity_change();

-- +goose StatementBegin
CREATE FUNCTION prevent_space_delete() RETURNS trigger AS $$
BEGIN
	RAISE EXCEPTION 'a Space must be decommissioned, not deleted';
END;
$$ LANGUAGE plpgsql;
-- +goose StatementEnd

CREATE TRIGGER spaces_delete_rejected
    BEFORE DELETE ON spaces
    FOR EACH ROW EXECUTE FUNCTION prevent_space_delete();
