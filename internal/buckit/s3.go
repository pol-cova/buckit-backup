package buckit

import (
	"context"
	"errors"
	"io"
	"os"
	"regexp"
	"strings"

	"github.com/minio/minio-go/v7"
	"github.com/minio/minio-go/v7/pkg/credentials"
)

var endpointPart = regexp.MustCompile(`^[a-z0-9]+(?:-[a-z0-9]+)*$`)

type s3Target struct {
	client *minio.Client
	bucket string
	prefix string
}

func s3Options(scheme string, s Settings) (endpoint, region string, err error) {
	endpoint, region = s.Endpoint, s.Region
	if region == "" {
		region = os.Getenv("AWS_REGION")
	}
	if region == "" {
		region = os.Getenv("AWS_DEFAULT_REGION")
	}
	if endpoint != "" {
		return endpoint, region, nil
	}
	switch scheme {
	case "s3":
		return "https://s3.amazonaws.com", region, nil
	case "minio":
		return "", "", errors.New("set BUCKIT_S3_ENDPOINT for MinIO")
	case "r2":
		if !endpointPart.MatchString(s.R2Account) {
			return "", "", errors.New("set BUCKIT_R2_ACCOUNT_ID or BUCKIT_S3_ENDPOINT for Cloudflare R2")
		}
		return "https://" + s.R2Account + ".r2.cloudflarestorage.com", "auto", nil
	case "b2", "wasabi", "spaces":
		if !endpointPart.MatchString(region) {
			return "", "", errors.New("set BUCKIT_S3_REGION to your bucket region")
		}
		switch scheme {
		case "b2":
			return "https://s3." + region + ".backblazeb2.com", region, nil
		case "wasabi":
			return "https://s3." + region + ".wasabisys.com", region, nil
		default:
			return "https://" + region + ".digitaloceanspaces.com", region, nil
		}
	}
	return "", "", errors.New("unknown S3 provider")
}

func newS3(scheme, bucket, prefix string, s Settings) (Target, error) {
	endpoint, region, err := s3Options(scheme, s)
	if err != nil {
		return nil, err
	}
	u, err := secureEndpoint(endpoint)
	if err != nil {
		return nil, err
	}
	if u.Path != "" && u.Path != "/" {
		return nil, errors.New("the S3 endpoint must not include a path")
	}
	if (s.S3Key == "") != (s.S3Secret == "") {
		return nil, errors.New("supply both the S3 access key and secret key")
	}
	var creds *credentials.Credentials
	if s.S3Key != "" {
		creds = credentials.NewStaticV4(s.S3Key, s.S3Secret, s.S3Session)
	} else {
		providers := []credentials.Provider{&credentials.EnvAWS{}, &credentials.FileAWSCredentials{}}
		if scheme == "s3" && s.Endpoint == "" {
			providers = append(providers, &credentials.IAM{})
		}
		creds = credentials.NewChainCredentials(providers)
	}
	lookup := minio.BucketLookupAuto
	if s.Endpoint != "" || scheme != "s3" {
		lookup = minio.BucketLookupPath
	}
	client, err := minio.New(u.Host, &minio.Options{
		Creds: creds, Secure: u.Scheme == "https", Region: region, BucketLookup: lookup,
	})
	if err != nil {
		return nil, err
	}
	return &s3Target{client: client, bucket: bucket, prefix: prefix}, nil
}

func (s *s3Target) Put(ctx context.Context, key string, r io.Reader) error {
	size := int64(-1)
	if known, ok := r.(interface{ Len() int }); ok {
		size = int64(known.Len())
	}
	_, err := s.client.PutObject(ctx, s.bucket, objectKey(s.prefix, key), r, size, minio.PutObjectOptions{
		ContentType: "application/octet-stream", PartSize: 8 << 20, DisableContentSha256: false,
	})
	return err
}

func (s *s3Target) Open(ctx context.Context, key string) (io.ReadCloser, error) {
	return s.client.GetObject(ctx, s.bucket, objectKey(s.prefix, key), minio.GetObjectOptions{})
}

func (s *s3Target) List(ctx context.Context, prefix string) ([]string, error) {
	var out []string
	for item := range s.client.ListObjects(ctx, s.bucket, minio.ListObjectsOptions{
		Prefix: objectKey(s.prefix, prefix), Recursive: true,
	}) {
		if item.Err != nil {
			return nil, item.Err
		}
		name := item.Key
		if s.prefix != "" {
			name = strings.TrimPrefix(name, s.prefix+"/")
		}
		out = append(out, name)
	}
	return out, nil
}

func (s *s3Target) Delete(ctx context.Context, key string) error {
	return s.client.RemoveObject(ctx, s.bucket, objectKey(s.prefix, key), minio.RemoveObjectOptions{})
}
func (*s3Target) Close() error { return nil }
