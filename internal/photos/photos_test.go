package photos

import (
	"os"
	"testing"

	"github.com/google/uuid"
)

// Needs a storage, which CI starts. The README tells how to run it locally.
func TestStore(t *testing.T) {
	endpoint := os.Getenv("S3_TEST_ENDPOINT")
	if endpoint == "" {
		t.Skip("S3_TEST_ENDPOINT is not set")
	}
	store, err := New(endpoint, os.Getenv("S3_ACCESS_KEY"), os.Getenv("S3_SECRET_KEY"), "test-"+uuid.NewString())
	if err != nil {
		t.Fatal(err)
	}
	ctx := t.Context()
	first, second := uuid.New(), uuid.New()
	// The first one also creates the bucket.
	for _, id := range []uuid.UUID{first, second} {
		if err := store.Put(ctx, id, []byte("photo "+id.String())); err != nil {
			t.Fatal(err)
		}
	}
	if got, err := store.Get(ctx, first); err != nil || string(got) != "photo "+first.String() {
		t.Fatalf("get = %q, %v", got, err)
	}
	if err := store.Remove(ctx, first); err != nil {
		t.Fatal(err)
	}
	if _, err := store.Get(ctx, first); err == nil {
		t.Error("the removed photo is still there")
	}
	if err := store.Remove(ctx, second); err != nil {
		t.Fatal(err)
	}
	if err := store.client.RemoveBucket(ctx, store.bucket); err != nil {
		t.Error(err)
	}
}

func TestEndpointMustBeAnAddress(t *testing.T) {
	for _, endpoint := range []string{"", "localhost:9000", "ftp://localhost"} {
		if _, err := New(endpoint, "a", "b", "c"); err == nil {
			t.Errorf("%q was accepted", endpoint)
		}
	}
}
