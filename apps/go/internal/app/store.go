package app

import (
	"context"
	"fmt"

	"shutter/internal/objectstore"
	"shutter/internal/purge"
)

// RefusedDeletionError reports objects the Media Store did not delete. It
// carries the count alone: a key names a source fingerprint, and the store's
// reason is text Control did not write.
type RefusedDeletionError struct {
	Count int
}

func (err *RefusedDeletionError) Error() string {
	return fmt.Sprintf("the media store refused to delete %d objects", err.Count)
}

// mediaStore is the Media Store bucket as a Source Purge lists and empties it.
type mediaStore struct {
	client *objectstore.Client
}

var _ purge.ObjectStore = mediaStore{}

func (store mediaStore) List(ctx context.Context, prefix string, continuation string) (purge.ObjectPage, error) {
	page, err := store.client.List(ctx, prefix, continuation)
	if err != nil {
		return purge.ObjectPage{}, err
	}

	return purge.ObjectPage{Keys: page.Keys, Truncated: page.NextToken != "", NextContinuation: page.NextToken}, nil
}

// Delete removes the keys. A key the store refuses fails the whole call, so a
// purge never reports a source gone while one of its objects remains.
func (store mediaStore) Delete(ctx context.Context, keys []string) error {
	refused, err := store.client.DeleteObjects(ctx, keys)
	if err != nil {
		return err
	}
	if len(refused) > 0 {
		return &RefusedDeletionError{Count: len(refused)}
	}

	return nil
}
