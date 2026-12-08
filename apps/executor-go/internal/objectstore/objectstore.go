// Package objectstore writes Master Previews to the Media Store: an
// S3-compatible bucket addressed path-style, with requests signed by AWS
// Signature Version 4. It implements only the two calls an Executor makes.
package objectstore

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"time"
)

// Client puts and conditionally deletes objects in one bucket.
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
	var out strings.Builder
	for i := 0; i < len(path); i++ {
		c := path[i]
		if c == '/' || strings.IndexByte(unreserved, c) >= 0 {
			out.WriteByte(c)
		} else {
			fmt.Fprintf(&out, "%%%02X", c)
		}
	}

	return out.String()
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

// sign adds the Signature Version 4 headers to request, signing every header it carries.
func (client *Client) sign(request *http.Request, canonicalPath string, body []byte) {
	now := time.Now
	if client.Now != nil {
		now = client.Now
	}

	timestamp := now().UTC().Format("20060102T150405Z")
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
		"",
		canonicalHeaders.String(),
		signedHeaders,
		payloadHash,
	}, "\n")

	scope := date + "/" + client.Region + "/s3/aws4_request"
	stringToSign := strings.Join([]string{
		"AWS4-HMAC-SHA256",
		timestamp,
		scope,
		hexSHA256([]byte(canonicalRequest)),
	}, "\n")

	key := hmacSHA256([]byte("AWS4"+client.SecretAccessKey), date)
	key = hmacSHA256(key, client.Region)
	key = hmacSHA256(key, "s3")
	key = hmacSHA256(key, "aws4_request")
	signature := hex.EncodeToString(hmacSHA256(key, stringToSign))

	request.Header.Set("Authorization", fmt.Sprintf(
		"AWS4-HMAC-SHA256 Credential=%s/%s, SignedHeaders=%s, Signature=%s",
		client.AccessKeyID, scope, signedHeaders, signature,
	))
}

// send signs and sends one request for key and returns the response headers of a success.
func (client *Client) send(
	ctx context.Context,
	method string,
	key string,
	headers map[string]string,
	body []byte,
) (http.Header, error) {
	ctx, cancel := context.WithTimeout(ctx, requestTimeout)
	defer cancel()

	path := strings.TrimRight(client.Endpoint.Path, "/") + "/" + client.Bucket + "/" + key
	target := *client.Endpoint
	target.Path = path
	target.RawPath = encodePath(path)
	target.RawQuery = ""

	request, err := http.NewRequestWithContext(ctx, method, target.String(), bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	for name, value := range headers {
		request.Header.Set(name, value)
	}
	client.sign(request, target.RawPath, body)

	response, err := client.HTTP.Do(request)
	if err != nil {
		return nil, err
	}
	defer response.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(response.Body, 64*1024))
	if response.StatusCode < 200 || response.StatusCode > 299 {
		return nil, &StatusError{Status: response.StatusCode}
	}

	return response.Header, nil
}

// sendWithRetry resends a request the store did not answer, or answered with a
// throttle or a server error. Both calls are safe to repeat.
func (client *Client) sendWithRetry(
	ctx context.Context,
	method string,
	key string,
	headers map[string]string,
	body []byte,
) (http.Header, error) {
	var lastErr error
	for attempt := 0; attempt < attempts; attempt++ {
		if attempt > 0 {
			select {
			case <-ctx.Done():
				return nil, context.Cause(ctx)
			case <-time.After(retryDelay << (attempt - 1)):
			}
		}

		answered, err := client.send(ctx, method, key, headers, body)
		if err == nil {
			return answered, nil
		}
		if ctx.Err() != nil {
			return nil, context.Cause(ctx)
		}

		lastErr = err
		if status, answeredWithStatus := err.(*StatusError); answeredWithStatus && !status.retryable() {
			break
		}
	}

	return nil, lastErr
}

// Put writes an object and returns its ETag exactly as the store reported it,
// quotes included, or "" when the store sent none.
func (client *Client) Put(ctx context.Context, key string, body []byte, contentType string) (string, error) {
	answered, err := client.sendWithRetry(ctx, http.MethodPut, key, map[string]string{"Content-Type": contentType}, body)
	if err != nil {
		return "", err
	}

	return answered.Get("ETag"), nil
}

// DeleteIfMatch deletes an object only while its ETag is still etag, so a newer
// object under the same key is left alone.
func (client *Client) DeleteIfMatch(ctx context.Context, key string, etag string) error {
	_, err := client.sendWithRetry(ctx, http.MethodDelete, key, map[string]string{"If-Match": etag}, nil)

	return err
}
