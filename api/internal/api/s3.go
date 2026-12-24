package api

import (
	"bytes"
	"context"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
)

// S3Photos is Photos on one S3 bucket.
type S3Photos struct {
	Presign *s3.PresignClient
	Bucket  string
}

// NewS3Photos makes the presigner. Checksums are only added when S3 requires
// them: a presigned PUT must not sign a checksum of a body it hasn't seen.
func NewS3Photos(cfg aws.Config, bucket string) *S3Photos {
	client := s3.NewFromConfig(cfg, func(o *s3.Options) {
		o.RequestChecksumCalculation = aws.RequestChecksumCalculationWhenRequired
	})
	return &S3Photos{Presign: s3.NewPresignClient(client), Bucket: bucket}
}

func (p *S3Photos) UploadURL(ctx context.Context, key string, ttl time.Duration) (string, error) {
	req, err := p.Presign.PresignPutObject(ctx, &s3.PutObjectInput{
		Bucket:      &p.Bucket,
		Key:         &key,
		ContentType: aws.String("image/jpeg"), // signed: the Pi must send exactly this
	}, s3.WithPresignExpires(ttl))
	if err != nil {
		return "", err
	}
	return req.URL, nil
}

func (p *S3Photos) ViewURL(ctx context.Context, key string, ttl time.Duration) (string, error) {
	req, err := p.Presign.PresignGetObject(ctx, &s3.GetObjectInput{
		Bucket: &p.Bucket,
		Key:    &key,
	}, s3.WithPresignExpires(ttl))
	if err != nil {
		return "", err
	}
	return req.URL, nil
}

// S3Saver is PhotoSaver on the snapshots bucket (the alerts Lambda).
type S3Saver struct {
	Client *s3.Client
	Bucket string
}

func (p *S3Saver) SavePhoto(ctx context.Context, key string, jpeg []byte) error {
	_, err := p.Client.PutObject(ctx, &s3.PutObjectInput{
		Bucket: &p.Bucket, Key: &key, Body: bytes.NewReader(jpeg), ContentType: aws.String("image/jpeg"),
	})
	return err
}
