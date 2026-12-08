package protocol

import "bytes"

// RouteClass says which Delivery URL shapes a Space serves. It never changes
// after the Space is created.
type RouteClass string

const (
	RoutePublic  RouteClass = "public"
	RoutePrivate RouteClass = "private"
)

// ResolverType names a Source Resolver kind.
type ResolverType string

const (
	ResolverTemplate ResolverType = "template"
	ResolverS3       ResolverType = "s3"
	// ResolverUploadThing is the retired v1 kind: still read from old rows and
	// snapshots, never stored again.
	ResolverUploadThing ResolverType = "uploadthing"
)

// Placeholder is one `{name}` of a template resolver and what it accepts
// beyond the reference grammar.
type Placeholder struct {
	Name string
	// Allowed lists the only values the placeholder takes; nil means any
	// reference segment. A hostname placeholder always has a list.
	Allowed []string
}

// Resolver is one Source Resolver of a Space. Type says which fields apply.
type Resolver struct {
	ID   string
	Type ResolverType

	// URL and Placeholders describe a template resolver. Placeholders are in
	// the order they appear in the URL: hostname first, then path.
	URL          string
	Placeholders []Placeholder

	// Endpoint through KeyTemplate describe an s3 resolver. The credential
	// lives in the Space Registry beside the resolver, never in a policy.
	Endpoint    string
	Region      string
	Bucket      string
	PathStyle   bool
	KeyTemplate string

	// AllowedProjectIDs belongs to the retired uploadthing kind.
	AllowedProjectIDs []string
}

// PlaceholderNamed returns a template resolver's placeholder by name.
func (resolver Resolver) PlaceholderNamed(name string) (Placeholder, bool) {
	for _, placeholder := range resolver.Placeholders {
		if placeholder.Name == name {
			return placeholder, true
		}
	}

	return Placeholder{}, false
}

// writeMember appends one `"key":value` member to a JSON object under construction.
func writeMember(out *bytes.Buffer, key string, value any) error {
	if out.Len() > 1 {
		out.WriteByte(',')
	}

	encodedKey, err := MarshalJS(key)
	if err != nil {
		return err
	}
	encodedValue, err := MarshalJS(value)
	if err != nil {
		return err
	}
	out.Write(encodedKey)
	out.WriteByte(':')
	out.Write(encodedValue)

	return nil
}

func stringsOrEmpty(values []string) []string {
	if values == nil {
		return []string{}
	}

	return values
}

type placeholderPolicy struct {
	Allowed []string `json:"allowed,omitempty"`
}

// placeholderMap writes placeholders as a JSON object in their own order, which
// is the order a consumer lists them in.
type placeholderMap []Placeholder

func (placeholders placeholderMap) MarshalJSON() ([]byte, error) {
	var out bytes.Buffer
	out.WriteByte('{')
	for _, placeholder := range placeholders {
		if err := writeMember(&out, placeholder.Name, placeholderPolicy{Allowed: placeholder.Allowed}); err != nil {
			return nil, err
		}
	}
	out.WriteByte('}')

	return out.Bytes(), nil
}

// MarshalJSON writes the resolver as the protocol's wire object for its type.
func (resolver Resolver) MarshalJSON() ([]byte, error) {
	switch resolver.Type {
	case ResolverTemplate:
		return MarshalJS(struct {
			ID           string         `json:"id"`
			Type         ResolverType   `json:"type"`
			URL          string         `json:"url"`
			Placeholders placeholderMap `json:"placeholders"`
		}{resolver.ID, resolver.Type, resolver.URL, placeholderMap(resolver.Placeholders)})
	case ResolverS3:
		return MarshalJS(struct {
			ID          string       `json:"id"`
			Type        ResolverType `json:"type"`
			Endpoint    string       `json:"endpoint"`
			Region      string       `json:"region"`
			Bucket      string       `json:"bucket"`
			PathStyle   bool         `json:"pathStyle"`
			KeyTemplate string       `json:"keyTemplate"`
		}{resolver.ID, resolver.Type, resolver.Endpoint, resolver.Region, resolver.Bucket, resolver.PathStyle, resolver.KeyTemplate})
	default:
		return MarshalJS(struct {
			ID                string       `json:"id"`
			Type              ResolverType `json:"type"`
			AllowedProjectIDs []string     `json:"allowedProjectIds"`
		}{resolver.ID, resolver.Type, stringsOrEmpty(resolver.AllowedProjectIDs)})
	}
}

// SpacePolicy is the trusted configuration of one Shutter Space: its source
// allowlist, permitted qualities, and Source Resolvers. A value of this type has
// been through ParseSpacePolicy, so every field is canonical.
type SpacePolicy struct {
	ID                   string
	RouteClass           RouteClass
	Qualities            []int
	DefaultQuality       int
	AllowedSourceOrigins []SourceOriginRule
	Resolvers            []Resolver
}

// ResolverNamed returns the Space's resolver with the identifier.
func (policy SpacePolicy) ResolverNamed(id string) (Resolver, bool) {
	for _, resolver := range policy.Resolvers {
		if resolver.ID == id {
			return resolver, true
		}
	}

	return Resolver{}, false
}

// MarshalJSON writes the policy as the protocol's wire object.
func (policy SpacePolicy) MarshalJSON() ([]byte, error) {
	qualities := policy.Qualities
	if qualities == nil {
		qualities = []int{}
	}
	origins := policy.AllowedSourceOrigins
	if origins == nil {
		origins = []SourceOriginRule{}
	}
	resolvers := policy.Resolvers
	if resolvers == nil {
		resolvers = []Resolver{}
	}

	return MarshalJS(struct {
		ID                   string             `json:"id"`
		Qualities            []int              `json:"qualities"`
		DefaultQuality       int                `json:"defaultQuality"`
		AllowedSourceOrigins []SourceOriginRule `json:"allowedSourceOrigins"`
		RouteClass           RouteClass         `json:"routeClass"`
		Resolvers            []Resolver         `json:"resolvers"`
	}{policy.ID, qualities, policy.DefaultQuality, origins, policy.RouteClass, resolvers})
}
