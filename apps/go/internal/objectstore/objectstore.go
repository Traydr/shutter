// Package objectstore talks to the Media Store: an S3-compatible bucket
// addressed path-style, with requests signed by AWS Signature Version 4. It
// implements only the calls Shutter makes: an Executor puts and conditionally
// deletes a Master Preview, and Control lists and deletes a source's objects
// and presigns reads.
package objectstore

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"time"
)

// Client reads and writes the objects of one bucket.
type Client struct {
	// Endpoint is the store's base URL, such as an R2 account endpoint.
	Endpoint        *url.URL
	Region          string
	Bucket          string
	AccessKeyID     string
	SecretAccessKey string
	HTTP            *http.Client
	// Now is the signing clock; nil means time.Now.
	Now func() time.Time
}

const (
	// requestTimeout bounds one request to the store.
	requestTimeout = 60 * time.Second
	// attempts is how many times a request is sent before its failure is final.
	attempts = 3
)

// retryDelay is the pause before a retry. It is a variable only so tests can shorten it.
var retryDelay = 250 * time.Millisecond

// StatusError is an answer from the store that was not a success.
type StatusError struct {
	Status int
}

func (err *StatusError) Error() string {
	return fmt.Sprintf("media store answered %d", err.Status)
}

func (err *StatusError) retryable() bool {
	return err.Status == http.StatusTooManyRequests || err.Status >= 500
}

const unreserved = "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789-._~"

// encodePath URI-encodes every byte of an object path but the unreserved
// characters and "/", which is the canonical form Signature Version 4 signs for S3.
func encodePath(path string) string {
	return encode(path, true)
}

// encodeComponent URI-encodes every byte but the unreserved characters, the
// form Signature Version 4 signs query keys and values in.
func encodeComponent(value string) string {
	return encode(value, false)
}

func encode(value string, keepSlash bool) string {
	var out strings.Builder
	for i := 0; i < len(value); i++ {
		c := value[i]
		if keepSlash && c == '/' || strings.IndexByte(unreserved, c) >= 0 {
			out.WriteByte(c)
		} else {
			fmt.Fprintf(&out, "%%%02X", c)
		}
	}

	return out.String()
}

// canonicalQueryString writes query parameters in the canonical form Signature
// Version 4 signs: sorted by encoded name, each name and value percent-encoded.
func canonicalQueryString(query map[string]string) string {
	names := make([]string, 0, len(query))
	encoded := make(map[string]string, len(query))
	for name, value := range query {
		encodedName := encodeComponent(name)
		names = append(names, encodedName)
		encoded[encodedName] = encodeComponent(value)
	}
	sort.Strings(names)

	pairs := make([]string, len(names))
	for index, name := range names {
		pairs[index] = name + "=" + encoded[name]
	}

	return strings.Join(pairs, "&")
}

func hmacSHA256(key []byte, message string) []byte {
	mac := hmac.New(sha256.New, key)
	mac.Write([]byte(message))

	return mac.Sum(nil)
}

func hexSHA256(data []byte) string {
	sum := sha256.Sum256(data)

	return hex.EncodeToString(sum[:])
}

func (client *Client) now() time.Time {
	if client.Now != nil {
		return client.Now()
	}

	return time.Now()
}

// sign adds the Signature Version 4 headers to a request without a query,
// signing every header it carries.
func (client *Client) sign(request *http.Request, canonicalPath string, body []byte) {
	client.signQuery(request, canonicalPath, "", body)
}

// signQuery adds the Signature Version 4 headers to request, signing every
// header it carries. canonicalQuery is the query in its canonical form: sorted
// and percent-encoded, exactly as the request sends it.
func (client *Client) signQuery(request *http.Request, canonicalPath string, canonicalQuery string, body []byte) {
	timestamp := client.now().UTC().Format(timestampLayout)
	date := timestamp[:8]
	payloadHash := hexSHA256(body)
	request.Header.Set("X-Amz-Content-Sha256", payloadHash)
	request.Header.Set("X-Amz-Date", timestamp)

	headers := map[string]string{"host": request.URL.Host}
	names := []string{"host"}
	for name, values := range request.Header {
		lowered := strings.ToLower(name)
		headers[lowered] = strings.TrimSpace(strings.Join(values, ","))
		names = append(names, lowered)
	}
	sort.Strings(names)

	var canonicalHeaders strings.Builder
	for _, name := range names {
		canonicalHeaders.WriteString(name + ":" + headers[name] + "\n")
	}

	signedHeaders := strings.Join(names, ";")
	canonicalRequest := strings.Join([]string{
		request.Method,
		canonicalPath,
		canonicalQuery,
		canonicalHeaders.String(),
		signedHeaders,
		payloadHash,
	}, "\n")

	scope := credentialScope(date, client.Region)
	signature := signature(client.SecretAccessKey, date, client.Region, timestamp, scope, canonicalRequest)

	request.Header.Set("Authorization", fmt.Sprintf(
		"AWS4-HMAC-SHA256 Credential=%s/%s, SignedHeaders=%s, Signature=%s",
		client.AccessKeyID, scope, signedHeaders, signature,
	))
}

const timestampLayout = "20060102T150405Z"

func credentialScope(date string, region string) string {
	return date + "/" + region + "/s3/aws4_request"
}

// signature derives the signing key for one day, region, and service, and signs
// the canonical request with it.
func signature(secretAccessKey, date, region, timestamp, scope, canonicalRequest string) string {
	stringToSign := strings.Join([]string{
		"AWS4-HMAC-SHA256",
		timestamp,
		scope,
		hexSHA256([]byte(canonicalRequest)),
	}, "\n")

	key := hmacSHA256([]byte("AWS4"+secretAccessKey), date)
	key = hmacSHA256(key, region)
	key = hmacSHA256(key, "s3")
	key = hmacSHA256(key, "aws4_request")

	return hex.EncodeToString(hmacSHA256(key, stringToSign))
}

// exchange is one request to the bucket or to an object in it.
type exchange struct {
	method string
	// key is the object key, or "" for a request to the bucket itself.
	key string
	// query holds the request's query parameters; nil for none.
	query   map[string]string
	headers map[string]string
	body    []byte
	// keep is how many bytes of a successful answer's body to return; 0 discards it.
	keep int64
}

// answer is a successful response: its headers, and its body when the exchange kept it.
type answer struct {
	header http.Header
	body   []byte
}

// errAnswerTooLarge reports a body longer than the exchange was willing to keep.
var errAnswerTooLarge = errors.New("media store answer is too large")

// send signs and sends one request and returns the answer of a success.
func (client *Client) send(ctx context.Context, call exchange) (answer, error) {
	ctx, cancel := context.WithTimeout(ctx, requestTimeout)
	defer cancel()

	path := strings.TrimRight(client.Endpoint.Path, "/") + "/" + client.Bucket
	if call.key != "" {
		path += "/" + call.key
	}
	canonicalQuery := canonicalQueryString(call.query)
	target := *client.Endpoint
	target.Path = path
	target.RawPath = encodePath(path)
	target.RawQuery = canonicalQuery

	request, err := http.NewRequestWithContext(ctx, call.method, target.String(), bytes.NewReader(call.body))
	if err != nil {
		return answer{}, err
	}
	for name, value := range call.headers {
		request.Header.Set(name, value)
	}
	client.signQuery(request, target.RawPath, canonicalQuery, call.body)

	response, err := client.HTTP.Do(request)
	if err != nil {
		return answer{}, err
	}
	defer response.Body.Close()
	if response.StatusCode < 200 || response.StatusCode > 299 || call.keep == 0 {
		_, _ = io.Copy(io.Discard, io.LimitReader(response.Body, 64*1024))
	}
	if response.StatusCode < 200 || response.StatusCode > 299 {
		return answer{}, &StatusError{Status: response.StatusCode}
	}
	if call.keep == 0 {
		return answer{header: response.Header}, nil
	}

	body, err := io.ReadAll(io.LimitReader(response.Body, call.keep+1))
	if err != nil {
		return answer{}, err
	}
	if int64(len(body)) > call.keep {
		return answer{}, errAnswerTooLarge
	}

	return answer{header: response.Header, body: body}, nil
}

// sendWithRetry resends a request the store did not answer, or answered with a
// throttle or a server error. Every call this package makes is safe to repeat.
func (client *Client) sendWithRetry(ctx context.Context, call exchange) (answer, error) {
	var lastErr error
	for attempt := 0; attempt < attempts; attempt++ {
		if attempt > 0 {
			select {
			case <-ctx.Done():
				return answer{}, context.Cause(ctx)
			case <-time.After(retryDelay << (attempt - 1)):
			}
		}

		answered, err := client.send(ctx, call)
		if err == nil {
			return answered, nil
		}
		if ctx.Err() != nil {
			return answer{}, context.Cause(ctx)
		}

		lastErr = err
		if status, answeredWithStatus := err.(*StatusError); answeredWithStatus && !status.retryable() {
			break
		}
		if errors.Is(err, errAnswerTooLarge) {
			break
		}
	}

	return answer{}, lastErr
}

// Put writes an object and returns its ETag exactly as the store reported it,
// quotes included, or "" when the store sent none.
func (client *Client) Put(ctx context.Context, key string, body []byte, contentType string) (string, error) {
	answered, err := client.sendWithRetry(ctx, exchange{
		method: http.MethodPut, key: key, headers: map[string]string{"Content-Type": contentType}, body: body,
	})
	if err != nil {
		return "", err
	}

	return answered.header.Get("ETag"), nil
}

// DeleteIfMatch deletes an object only while its ETag is still etag, so a newer
// object under the same key is left alone.
func (client *Client) DeleteIfMatch(ctx context.Context, key string, etag string) error {
	_, err := client.sendWithRetry(ctx, exchange{
		method: http.MethodDelete, key: key, headers: map[string]string{"If-Match": etag},
	})

	return err
}
