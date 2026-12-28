package storage

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"

	"github.com/aws/aws-sdk-go-v2/aws"
	awsconfig "github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/s3"
)

type S3Config struct {
	Endpoint        string `json:"endpoint"`
	Region          string `json:"region"`
	Bucket          string `json:"bucket"`
	Prefix          string `json:"prefix"`
	AccessKeyID     string `json:"access_key_id"`
	SecretAccessKey string `json:"secret_access_key"`
	ForcePathStyle  bool   `json:"force_path_style"`
}

type S3Driver struct {
	client *s3.Client
	bucket string
	prefix string
}

func NewS3Driver(configJSON []byte) (BackendDriver, error) {
	var cfg S3Config
	if err := json.Unmarshal(configJSON, &cfg); err != nil {
		return nil, fmt.Errorf("parse s3 config: %w", err)
	}
	if strings.TrimSpace(cfg.Bucket) == "" {
		return nil, errors.New("s3 bucket is required")
	}
	if strings.TrimSpace(cfg.AccessKeyID) == "" || strings.TrimSpace(cfg.SecretAccessKey) == "" {
		return nil, errors.New("s3 access_key_id and secret_access_key are required")
	}
	region := strings.TrimSpace(cfg.Region)
	if region == "" {
		region = "us-east-1"
	}

	awsCfg, err := awsconfig.LoadDefaultConfig(
		context.Background(),
		awsconfig.WithRegion(region),
		awsconfig.WithCredentialsProvider(credentials.NewStaticCredentialsProvider(cfg.AccessKeyID, cfg.SecretAccessKey, "")),
	)
	if err != nil {
		return nil, fmt.Errorf("load aws config: %w", err)
	}

	client := s3.NewFromConfig(awsCfg, func(o *s3.Options) {
		o.UsePathStyle = cfg.ForcePathStyle
		if ep := strings.TrimSpace(cfg.Endpoint); ep != "" {
			o.BaseEndpoint = aws.String(ep)
		}
		// Keep broad compatibility with S3-compatible providers (MinIO, R2, B2, mocks).
		o.RequestChecksumCalculation = aws.RequestChecksumCalculationWhenRequired
		o.ResponseChecksumValidation = aws.ResponseChecksumValidationWhenRequired
	})

	return &S3Driver{
		client: client,
		bucket: cfg.Bucket,
		prefix: cfg.Prefix,
	}, nil
}

func (d *S3Driver) Type() string { return "s3" }

func (d *S3Driver) Put(ctx context.Context, key string, r io.Reader, size int64) (*PutResult, error) {
	fullKey := joinPrefixKey(d.prefix, key)
	input := &s3.PutObjectInput{
		Bucket: aws.String(d.bucket),
		Key:    aws.String(fullKey),
		Body:   r,
	}
	if size >= 0 {
		input.ContentLength = aws.Int64(size)
	}
	if _, err := d.client.PutObject(ctx, input); err != nil {
		return nil, fmt.Errorf("s3 PutObject %q: %w", fullKey, err)
	}
	return &PutResult{
		RemoteRef: fullKey,
		Size:      size,
	}, nil
}

func (d *S3Driver) GetRange(ctx context.Context, key string, remoteRef string, offset int64, length int64) (io.ReadCloser, error) {
	fullKey := remoteRef
	if fullKey == "" {
		fullKey = joinPrefixKey(d.prefix, key)
	}
	input := &s3.GetObjectInput{
		Bucket: aws.String(d.bucket),
		Key:    aws.String(fullKey),
	}
	if offset > 0 || length > 0 {
		var rangeHeader string
		if length > 0 {
			rangeHeader = fmt.Sprintf("bytes=%d-%d", offset, offset+length-1)
		} else {
			rangeHeader = fmt.Sprintf("bytes=%d-", offset)
		}
		input.Range = aws.String(rangeHeader)
	}
	resp, err := d.client.GetObject(ctx, input)
	if err != nil {
		return nil, fmt.Errorf("s3 GetObject %q: %w", fullKey, err)
	}
	return resp.Body, nil
}

func (d *S3Driver) Delete(ctx context.Context, key string, remoteRef string) error {
	fullKey := remoteRef
	if fullKey == "" {
		fullKey = joinPrefixKey(d.prefix, key)
	}
	_, err := d.client.DeleteObject(ctx, &s3.DeleteObjectInput{
		Bucket: aws.String(d.bucket),
		Key:    aws.String(fullKey),
	})
	if err != nil {
		return fmt.Errorf("s3 DeleteObject %q: %w", fullKey, err)
	}
	return nil
}

func (d *S3Driver) Stat(ctx context.Context, key string, remoteRef string) (int64, error) {
	fullKey := remoteRef
	if fullKey == "" {
		fullKey = joinPrefixKey(d.prefix, key)
	}
	resp, err := d.client.HeadObject(ctx, &s3.HeadObjectInput{
		Bucket: aws.String(d.bucket),
		Key:    aws.String(fullKey),
	})
	if err != nil {
		return 0, fmt.Errorf("s3 HeadObject %q: %w", fullKey, err)
	}
	if resp.ContentLength == nil {
		return 0, nil
	}
	return *resp.ContentLength, nil
}

func (d *S3Driver) TestConnection(ctx context.Context) error {
	_, err := d.client.HeadBucket(ctx, &s3.HeadBucketInput{
		Bucket: aws.String(d.bucket),
	})
	if err != nil {
		return fmt.Errorf("s3 HeadBucket %q: %w", d.bucket, err)
	}
	return nil
}

func (d *S3Driver) Close() error { return nil }
