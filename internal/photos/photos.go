// Package photos keeps photos in an object storage that speaks the S3 protocol, such as MinIO.
package photos

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/url"

	"github.com/google/uuid"
	"github.com/minio/minio-go/v7"
	"github.com/minio/minio-go/v7/pkg/credentials"
)

type Store struct {
	client *minio.Client
	bucket string
}

// New does not connect, so the API can start while the storage is down.
func New(endpoint, accessKey, secretKey, bucket string) (*Store, error) {
	u, err := url.Parse(endpoint)
	if err != nil || u.Host == "" || (u.Scheme != "http" && u.Scheme != "https") {
		return nil, errors.New("the storage endpoint must be an address such as http://localhost:9000")
	}
	client, err := minio.New(u.Host, &minio.Options{
		Creds:  credentials.NewStaticV4(accessKey, secretKey, ""),
		Secure: u.Scheme == "https",
		// By default it tries for so long that the person gives up first.
		MaxRetries: 2,
	})
	if err != nil {
		return nil, err
	}
	return &Store{client: client, bucket: bucket}, nil
}

// Put saves a JPEG. It creates the bucket, which is private, if there is none yet.
func (s *Store) Put(ctx context.Context, id uuid.UUID, jpeg []byte) error {
	put := func() error {
		_, err := s.client.PutObject(ctx, s.bucket, id.String(), bytes.NewReader(jpeg), int64(len(jpeg)),
			minio.PutObjectOptions{ContentType: "image/jpeg"})
		return err
	}
	err := put()
	if minio.ToErrorResponse(err).Code != minio.NoSuchBucket {
		return err
	}
	err = s.client.MakeBucket(ctx, s.bucket, minio.MakeBucketOptions{})
	if err != nil && minio.ToErrorResponse(err).Code != minio.BucketAlreadyOwnedByYou {
		return err
	}
	return put()
}

func (s *Store) Get(ctx context.Context, id uuid.UUID) ([]byte, error) {
	object, err := s.client.GetObject(ctx, s.bucket, id.String(), minio.GetObjectOptions{})
	if err != nil {
		return nil, err
	}
	defer object.Close()
	return io.ReadAll(object)
}

func (s *Store) Remove(ctx context.Context, id uuid.UUID) error {
	return s.client.RemoveObject(ctx, s.bucket, id.String(), minio.RemoveObjectOptions{})
}
