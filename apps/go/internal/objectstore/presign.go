package objectstore

import (
	"errors"
	"net/url"
	"strconv"
	"strings"
	"time"
)

// MaxPresignLifetime is the longest a Signature Version 4 presigned URL may live.
const MaxPresignLifetime = 7 * 24 * time.Hour

// DefaultRegion is the signing region of a store that has none, such as R2.
const DefaultRegion = "auto"

// ErrPresign reports a presign input that cannot produce a usable URL. It names
// no key, endpoint, or credential.
var ErrPresign = errors.New("the presign request is not valid")

// GetPresign describes one presigned read of an object.
type GetPresign struct {
	// Endpoint is the store's base URL. A path on it is kept in front of the object.
	Endpoint *url.URL
	// Region is the signing region; empty means DefaultRegion.
	Region string
	Bucket string
	// PathStyle puts the bucket in the path. Otherwise it is a label in front of
	// the endpoint's host, which only a bucket name without dots can be.
	PathStyle       bool
	AccessKeyID     string
	SecretAccessKey string
	// Key is the object key, unencoded.
	Key string
	// Expires is how long the URL stays valid, in whole seconds.
	Expires time.Duration
	// At is the signing time.
	At time.Time
}

// hostWithoutDefaultPort is the host a client sends for the URL: every HTTP
// client drops the scheme's default port from the Host header, and the
// signature covers that header.
func hostWithoutDefaultPort(endpoint *url.URL) string {
	host := strings.ToLower(endpoint.Host)
	switch {
	case endpoint.Scheme == "https":
		return strings.TrimSuffix(host, ":443")
	case endpoint.Scheme == "http":
		return strings.TrimSuffix(host, ":80")
	default:
		return host
	}
}

// PresignGet returns a URL that reads one object for a limited time without a
// credential. The URL is the one the AWS SDK for JavaScript produces for
// GetObject with the same inputs, query parameters included, so a location
// Control hands out is the same whichever implementation signed it.
func PresignGet(input GetPresign) (string, error) {
	seconds := int64(input.Expires / time.Second)
	if input.Endpoint == nil || input.Endpoint.Host == "" || input.Bucket == "" || input.Key == "" ||
		input.AccessKeyID == "" || input.SecretAccessKey == "" ||
		seconds < 1 || input.Expires > MaxPresignLifetime {
		return "", ErrPresign
	}
	scheme := strings.ToLower(input.Endpoint.Scheme)
	if scheme != "https" && scheme != "http" {
		return "", ErrPresign
	}

	region := input.Region
	if region == "" {
		region = DefaultRegion
	}

	endpoint := *input.Endpoint
	endpoint.Scheme = scheme
	host := hostWithoutDefaultPort(&endpoint)
	path := strings.TrimRight(endpoint.Path, "/")
	if input.PathStyle {
		path += "/" + input.Bucket
	} else {
		host = input.Bucket + "." + host
	}
	path += "/" + input.Key
	canonicalPath := encodePath(path)

	timestamp := input.At.UTC().Format(timestampLayout)
	date := timestamp[:8]
	scope := credentialScope(date, region)
	query := map[string]string{
		"X-Amz-Algorithm":      "AWS4-HMAC-SHA256",
		"X-Amz-Content-Sha256": unsignedPayload,
		"X-Amz-Credential":     input.AccessKeyID + "/" + scope,
		"X-Amz-Date":           timestamp,
		"X-Amz-Expires":        strconv.FormatInt(seconds, 10),
		"X-Amz-SignedHeaders":  "host",
		// The SDK names the operation and asks for the object's checksum headers
		// on every GetObject; both are part of what it signs.
		"x-amz-checksum-mode": "ENABLED",
		"x-id":                "GetObject",
	}
	canonicalQuery := canonicalQueryString(query)

	canonicalRequest := strings.Join([]string{
		"GET",
		canonicalPath,
		canonicalQuery,
		"host:" + host + "\n",
		"host",
		unsignedPayload,
	}, "\n")
	query["X-Amz-Signature"] = signature(input.SecretAccessKey, date, region, timestamp, scope, canonicalRequest)

	return scheme + "://" + host + canonicalPath + "?" + canonicalQueryString(query), nil
}

const unsignedPayload = "UNSIGNED-PAYLOAD"

// PresignGet returns a URL that reads one object of the bucket for a limited
// time. The Media Store is addressed path-style.
func (client *Client) PresignGet(key string, expires time.Duration) (string, error) {
	return PresignGet(GetPresign{
		Endpoint:        client.Endpoint,
		Region:          client.Region,
		Bucket:          client.Bucket,
		PathStyle:       true,
		AccessKeyID:     client.AccessKeyID,
		SecretAccessKey: client.SecretAccessKey,
		Key:             key,
		Expires:         expires,
		At:              client.now(),
	})
}

// encodeURIComponent percent-encodes text as JavaScript's encodeURIComponent
// does: every byte except unreserved characters and `!*'()`.
func encodeURIComponent(text string) string {
	var out strings.Builder
	for i := 0; i < len(text); i++ {
		c := text[i]
		if strings.IndexByte(unreserved, c) >= 0 || strings.IndexByte("!*'()", c) >= 0 {
			out.WriteByte(c)
		} else {
			out.WriteByte('%')
			out.WriteByte("0123456789ABCDEF"[c>>4])
			out.WriteByte("0123456789ABCDEF"[c&0x0f])
		}
	}

	return out.String()
}

// SourcePrefix is the URL prefix every presigned Media Store read sits under:
// the endpoint followed by the bucket, because the Media Store is addressed
// path-style. imgproxy must allow it, or no Master Preview can be optimized.
func SourcePrefix(endpoint *url.URL, bucket string) string {
	normalized := *endpoint
	normalized.Scheme = strings.ToLower(endpoint.Scheme)
	path := normalized.EscapedPath()
	if path == "" {
		path = "/"
	}

	return normalized.Scheme + "://" + hostWithoutDefaultPort(&normalized) +
		strings.TrimRight(path, "/") + "/" + encodeURIComponent(bucket)
}
