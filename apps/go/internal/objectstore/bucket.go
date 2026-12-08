package objectstore

import (
	"bytes"
	"context"
	"crypto/md5"
	"encoding/base64"
	"encoding/xml"
	"errors"
	"net/http"
)

const (
	// listAnswerLimit bounds a listing page. A page holds at most a thousand
	// keys, each at most 1024 bytes before XML escaping.
	listAnswerLimit = 16 << 20
	// deleteAnswerLimit bounds the answer to a quiet delete, which lists only failures.
	deleteAnswerLimit = 4 << 20
	// deleteBatch is the most keys one DeleteObjects request may name.
	deleteBatch = 1000
)

// ErrPagination reports a listing that says it is truncated but gives no token
// to continue from.
var ErrPagination = errors.New("media store listing pagination failed")

// ErrAnswerMalformed reports an answer that is not the XML the call expects.
var ErrAnswerMalformed = errors.New("media store answer is malformed")

// ListPage is one page of the keys under a prefix.
type ListPage struct {
	Keys []string
	// NextToken continues the listing; "" on the last page.
	NextToken string
}

type listBucketResult struct {
	XMLName               xml.Name `xml:"ListBucketResult"`
	IsTruncated           bool     `xml:"IsTruncated"`
	NextContinuationToken string   `xml:"NextContinuationToken"`
	Contents              []struct {
		Key *string `xml:"Key"`
	} `xml:"Contents"`
}

// List returns one page of the keys that start with prefix. continuationToken
// is the NextToken of the page before, or "" for the first page.
func (client *Client) List(ctx context.Context, prefix string, continuationToken string) (ListPage, error) {
	query := map[string]string{"list-type": "2", "prefix": prefix}
	if continuationToken != "" {
		query["continuation-token"] = continuationToken
	}

	answered, err := client.sendWithRetry(ctx, exchange{method: http.MethodGet, query: query, keep: listAnswerLimit})
	if err != nil {
		return ListPage{}, err
	}

	var result listBucketResult
	if err := xml.Unmarshal(answered.body, &result); err != nil {
		return ListPage{}, ErrAnswerMalformed
	}

	page := ListPage{Keys: make([]string, 0, len(result.Contents))}
	for _, object := range result.Contents {
		if object.Key != nil {
			page.Keys = append(page.Keys, *object.Key)
		}
	}
	if result.IsTruncated {
		if result.NextContinuationToken == "" {
			return ListPage{}, ErrPagination
		}
		page.NextToken = result.NextContinuationToken
	}

	return page, nil
}

// DeleteFailure is one object the store did not delete, and the store's code for why.
type DeleteFailure struct {
	Key  string
	Code string
}

type deleteRequest struct {
	XMLName xml.Name       `xml:"http://s3.amazonaws.com/doc/2006-03-01/ Delete"`
	Objects []deleteObject `xml:"Object"`
	Quiet   bool           `xml:"Quiet"`
}

type deleteObject struct {
	Key string `xml:"Key"`
}

type deleteResult struct {
	XMLName xml.Name `xml:"DeleteResult"`
	Errors  []struct {
		Key  string `xml:"Key"`
		Code string `xml:"Code"`
	} `xml:"Error"`
}

// DeleteObjects deletes the named objects, a thousand per request, and returns
// the ones the store refused. A key that names no object is not a failure. The
// error is for a request the store did not accept at all; objects of earlier
// batches are then already gone.
func (client *Client) DeleteObjects(ctx context.Context, keys []string) ([]DeleteFailure, error) {
	failures := []DeleteFailure{}
	for start := 0; start < len(keys); start += deleteBatch {
		batch := keys[start:min(start+deleteBatch, len(keys))]
		failed, err := client.deleteBatch(ctx, batch)
		if err != nil {
			return nil, err
		}
		failures = append(failures, failed...)
	}

	return failures, nil
}

func (client *Client) deleteBatch(ctx context.Context, keys []string) ([]DeleteFailure, error) {
	request := deleteRequest{Objects: make([]deleteObject, len(keys)), Quiet: true}
	for index, key := range keys {
		request.Objects[index] = deleteObject{Key: key}
	}

	var body bytes.Buffer
	body.WriteString(xml.Header)
	if err := xml.NewEncoder(&body).Encode(request); err != nil {
		return nil, err
	}

	// S3 refuses a multi-object delete without an integrity header. Content-MD5
	// is the one every S3-compatible store accepts.
	digest := md5.Sum(body.Bytes())
	answered, err := client.sendWithRetry(ctx, exchange{
		method: http.MethodPost,
		query:  map[string]string{"delete": ""},
		headers: map[string]string{
			"Content-MD5":  base64.StdEncoding.EncodeToString(digest[:]),
			"Content-Type": "application/xml",
		},
		body: body.Bytes(),
		keep: deleteAnswerLimit,
	})
	if err != nil {
		return nil, err
	}

	// A quiet delete with nothing to report may answer with an empty body.
	if len(bytes.TrimSpace(answered.body)) == 0 {
		return nil, nil
	}

	var result deleteResult
	if err := xml.Unmarshal(answered.body, &result); err != nil {
		return nil, ErrAnswerMalformed
	}

	failures := make([]DeleteFailure, len(result.Errors))
	for index, failure := range result.Errors {
		failures[index] = DeleteFailure{Key: failure.Key, Code: failure.Code}
	}

	return failures, nil
}
