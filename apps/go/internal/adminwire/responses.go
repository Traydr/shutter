package adminwire

import (
	"time"

	"shutter/internal/clock"
	"shutter/internal/protocol"
	"shutter/internal/registry"
)

// DeploymentCoverage is the coverage of what imgproxy must read by its deployed
// allowlist: active Space origins and, on the overview, the Media Store prefix.
type DeploymentCoverage struct {
	DerivedValue string
	Uncovered    []string
	// MediaStoreSource is the Media Store prefix counted in both fields; ""
	// when the deployment has none or the coverage is of one Space.
	MediaStoreSource string
}

// EdgeRefresh is the newest registry generation the Edge has reported serving.
type EdgeRefresh struct {
	Generation  int64
	RefreshedAt time.Time
}

// Overview is the body of the admin overview.
type Overview struct {
	Generation registry.Generation
	Spaces     []registry.SpaceRecord
	Coverage   DeploymentCoverage
	// EdgeRefresh is nil until an Edge has reported.
	EdgeRefresh *EdgeRefresh
	// EdgeBaseURL is "" when the deployment names no Edge.
	EdgeBaseURL string
}

// SpaceDetail is the body of one Space's admin page.
type SpaceDetail struct {
	Generation          int64
	Space               registry.SpaceRecord
	APITokens           []registry.APITokenSummary
	CapabilityKeys      []registry.CapabilityKeySummary
	ResolverCredentials []registry.ResolverCredentialSummary
	// Coverage is of this Space's origins alone.
	Coverage    DeploymentCoverage
	EdgeBaseURL string
}

// ResolverTestResult is what a resolver test reports; the resolved locator
// itself never travels.
type ResolverTestResult struct {
	// Outcome is "ok" or "failed".
	Outcome string
	Message string
	// SourceID and Host are "" when the reference did not resolve.
	SourceID string
	Host     string
	// Status is nil when the location was not fetched.
	Status *int
	// ContentType is "" when the location named no usable media type.
	ContentType string
	// ContentLength is nil when the location named no length.
	ContentLength *int64
}

type coverageWire struct {
	DerivedValue     string   `json:"derivedValue"`
	Uncovered        []string `json:"uncovered"`
	MediaStoreSource string   `json:"mediaStoreSource,omitempty"`
}

type spaceWire struct {
	Policy           protocol.SpacePolicy `json:"policy"`
	Status           registry.Status      `json:"status"`
	CreatedAt        string               `json:"createdAt"`
	UpdatedAt        string               `json:"updatedAt"`
	DecommissionedAt string               `json:"decommissionedAt,omitempty"`
}

type apiTokenWire struct {
	ID            int64  `json:"id"`
	Label         string `json:"label"`
	DisplayPrefix string `json:"displayPrefix"`
	CreatedAt     string `json:"createdAt"`
	LastUsedAt    string `json:"lastUsedAt,omitempty"`
	RevokedAt     string `json:"revokedAt,omitempty"`
}

type capabilityKeyWire struct {
	ID         int64  `json:"id"`
	KeyID      string `json:"keyId"`
	AcceptedAt string `json:"acceptedAt"`
	DisabledAt string `json:"disabledAt,omitempty"`
}

type credentialWire struct {
	ResolverID  string `json:"resolverId"`
	AccessKeyID string `json:"accessKeyId"`
	UpdatedAt   string `json:"updatedAt"`
}

type edgeRefreshWire struct {
	Generation  int64  `json:"generation"`
	RefreshedAt string `json:"refreshedAt"`
}

// optionalISO writes an instant that may be absent; "" is left out of the body.
func optionalISO(instant *time.Time) string {
	if instant == nil {
		return ""
	}

	return clock.ISO(*instant)
}

func coverageOf(coverage DeploymentCoverage) coverageWire {
	uncovered := coverage.Uncovered
	if uncovered == nil {
		uncovered = []string{}
	}

	return coverageWire{coverage.DerivedValue, uncovered, coverage.MediaStoreSource}
}

func spaceOf(record registry.SpaceRecord) spaceWire {
	return spaceWire{
		Policy:           record.Policy,
		Status:           record.Status,
		CreatedAt:        clock.ISO(record.CreatedAt),
		UpdatedAt:        clock.ISO(record.UpdatedAt),
		DecommissionedAt: optionalISO(record.DecommissionedAt),
	}
}

func apiTokenOf(summary registry.APITokenSummary) apiTokenWire {
	return apiTokenWire{
		ID:            summary.ID,
		Label:         summary.Label,
		DisplayPrefix: summary.DisplayPrefix,
		CreatedAt:     clock.ISO(summary.CreatedAt),
		LastUsedAt:    optionalISO(summary.LastUsedAt),
		RevokedAt:     optionalISO(summary.RevokedAt),
	}
}

func capabilityKeyOf(summary registry.CapabilityKeySummary) capabilityKeyWire {
	return capabilityKeyWire{
		ID:         summary.ID,
		KeyID:      summary.KeyID,
		AcceptedAt: clock.ISO(summary.AcceptedAt),
		DisabledAt: optionalISO(summary.DisabledAt),
	}
}

func project[Record any, Wire any](records []Record, wire func(Record) Wire) []Wire {
	projected := make([]Wire, len(records))
	for index, record := range records {
		projected[index] = wire(record)
	}

	return projected
}

// MarshalOverview writes the admin overview.
func MarshalOverview(overview Overview) ([]byte, error) {
	var edgeRefresh *edgeRefreshWire
	if overview.EdgeRefresh != nil {
		edgeRefresh = &edgeRefreshWire{overview.EdgeRefresh.Generation, clock.ISO(overview.EdgeRefresh.RefreshedAt)}
	}

	return protocol.MarshalJS(struct {
		Generation        int64            `json:"generation"`
		RegistryUpdatedAt string           `json:"registryUpdatedAt"`
		Spaces            []spaceWire      `json:"spaces"`
		Coverage          coverageWire     `json:"coverage"`
		EdgeRefresh       *edgeRefreshWire `json:"edgeRefresh,omitempty"`
		EdgeBaseURL       string           `json:"edgeBaseUrl,omitempty"`
	}{
		overview.Generation.Generation,
		clock.ISO(overview.Generation.UpdatedAt),
		project(overview.Spaces, spaceOf),
		coverageOf(overview.Coverage),
		edgeRefresh,
		overview.EdgeBaseURL,
	})
}

// MarshalSpaceDetail writes one Space with its credentials' audit records.
func MarshalSpaceDetail(detail SpaceDetail) ([]byte, error) {
	return protocol.MarshalJS(struct {
		Generation          int64               `json:"generation"`
		Space               spaceWire           `json:"space"`
		APITokens           []apiTokenWire      `json:"apiTokens"`
		CapabilityKeys      []capabilityKeyWire `json:"capabilityKeys"`
		ResolverCredentials []credentialWire    `json:"resolverCredentials"`
		Coverage            coverageWire        `json:"coverage"`
		EdgeBaseURL         string              `json:"edgeBaseUrl,omitempty"`
	}{
		detail.Generation,
		spaceOf(detail.Space),
		project(detail.APITokens, apiTokenOf),
		project(detail.CapabilityKeys, capabilityKeyOf),
		project(detail.ResolverCredentials, func(summary registry.ResolverCredentialSummary) credentialWire {
			return credentialWire{summary.ResolverID, summary.AccessKeyID, clock.ISO(summary.UpdatedAt)}
		}),
		coverageOf(detail.Coverage),
		detail.EdgeBaseURL,
	})
}

// MarshalSpaceMutation writes the answer to every Space or resolver mutation:
// the new generation and the Space as stored.
func MarshalSpaceMutation(mutation registry.Mutation[registry.SpaceRecord]) ([]byte, error) {
	return protocol.MarshalJS(struct {
		Generation int64     `json:"generation"`
		Space      spaceWire `json:"space"`
	}{mutation.Generation, spaceOf(mutation.Value)})
}

// MarshalResolverTestResult writes what a resolver test found.
func MarshalResolverTestResult(result ResolverTestResult) ([]byte, error) {
	return protocol.MarshalJS(struct {
		Outcome       string `json:"outcome"`
		Message       string `json:"message"`
		SourceID      string `json:"sourceId,omitempty"`
		Host          string `json:"host,omitempty"`
		Status        *int   `json:"status,omitempty"`
		ContentType   string `json:"contentType,omitempty"`
		ContentLength *int64 `json:"contentLength,omitempty"`
	}{
		result.Outcome, result.Message, result.SourceID, result.Host,
		result.Status, result.ContentType, result.ContentLength,
	})
}

// MarshalIssuedAPIToken writes a new API token with its secret, which is shown once.
func MarshalIssuedAPIToken(issued registry.Mutation[registry.IssuedAPIToken]) ([]byte, error) {
	return protocol.MarshalJS(struct {
		Generation int64        `json:"generation"`
		APIToken   apiTokenWire `json:"apiToken"`
		Secret     string       `json:"secret"`
	}{issued.Generation, apiTokenOf(issued.Value.APITokenSummary), issued.Value.Token})
}

// MarshalAPITokenMutation writes the answer to an API token revocation.
func MarshalAPITokenMutation(mutation registry.Mutation[registry.APITokenSummary]) ([]byte, error) {
	return protocol.MarshalJS(struct {
		Generation int64        `json:"generation"`
		APIToken   apiTokenWire `json:"apiToken"`
	}{mutation.Generation, apiTokenOf(mutation.Value)})
}

// MarshalIssuedCapabilityKey writes a new Capability Key with its base64url
// key material, which is shown once.
func MarshalIssuedCapabilityKey(issued registry.Mutation[registry.IssuedCapabilityKey]) ([]byte, error) {
	return protocol.MarshalJS(struct {
		Generation    int64             `json:"generation"`
		CapabilityKey capabilityKeyWire `json:"capabilityKey"`
		Secret        string            `json:"secret"`
	}{issued.Generation, capabilityKeyOf(issued.Value.CapabilityKeySummary), issued.Value.Key})
}

// MarshalCapabilityKeyMutation writes the answer to a Capability Key being disabled.
func MarshalCapabilityKeyMutation(mutation registry.Mutation[registry.CapabilityKeySummary]) ([]byte, error) {
	return protocol.MarshalJS(struct {
		Generation    int64             `json:"generation"`
		CapabilityKey capabilityKeyWire `json:"capabilityKey"`
	}{mutation.Generation, capabilityKeyOf(mutation.Value)})
}
