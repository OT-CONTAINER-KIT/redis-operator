/*
Copyright 2020 Opstree Solutions.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package backuputil

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/aws/aws-sdk-go-v2/aws"
	awsconfig "github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/feature/s3/transfermanager"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
)

// S3Params is everything needed to reach a bucket.
type S3Params struct {
	Bucket    string
	Region    string
	Endpoint  string
	AccessKey string
	SecretKey string
}

// ReadS3Credentials reads the access key pair through the uncached clientset;
// the manager's cached client would start a cluster-wide Secret informer.
func ReadS3Credentials(ctx context.Context, cs kubernetes.Interface, namespace, name string) (accessKey, secretKey string, err error) {
	secret, err := cs.CoreV1().Secrets(namespace).Get(ctx, name, metav1.GetOptions{})
	if err != nil {
		if apierrors.IsNotFound(err) {
			return "", "", fmt.Errorf("secret %q not found in namespace %q", name, namespace)
		}
		return "", "", fmt.Errorf("failed to look up secret %q: %w", name, err)
	}
	for _, key := range []string{"AWS_ACCESS_KEY_ID", "AWS_SECRET_ACCESS_KEY"} {
		if _, ok := secret.Data[key]; !ok {
			return "", "", fmt.Errorf("secret %q is missing required key %q", name, key)
		}
	}
	return string(secret.Data["AWS_ACCESS_KEY_ID"]), string(secret.Data["AWS_SECRET_ACCESS_KEY"]), nil
}

// NewS3Client builds an S3 client; a custom endpoint (MinIO etc.) switches it
// to path-style addressing.
func NewS3Client(ctx context.Context, p S3Params) (*s3.Client, error) {
	cfg, err := awsconfig.LoadDefaultConfig(ctx,
		awsconfig.WithRegion(p.Region),
		awsconfig.WithCredentialsProvider(credentials.NewStaticCredentialsProvider(p.AccessKey, p.SecretKey, "")),
	)
	if err != nil {
		return nil, fmt.Errorf("failed to load AWS config: %w", err)
	}
	return s3.NewFromConfig(cfg, func(o *s3.Options) {
		if p.Endpoint != "" {
			o.BaseEndpoint = &p.Endpoint
			o.UsePathStyle = true
		}
	}), nil
}

// ParseS3URI splits "s3://bucket/prefix". A location without the scheme is a
// prefix in defaultBucket.
func ParseS3URI(location, defaultBucket string) (bucket, prefix string, err error) {
	trimmed := strings.TrimSpace(location)
	if trimmed == "" {
		return "", "", fmt.Errorf("backup location must not be empty")
	}
	if rest, ok := strings.CutPrefix(trimmed, "s3://"); ok {
		b, p, found := strings.Cut(rest, "/")
		if !found || b == "" || p == "" {
			return "", "", fmt.Errorf("malformed backup location %q; expected s3://<bucket>/<prefix>", location)
		}
		return b, strings.Trim(p, "/"), nil
	}
	if defaultBucket == "" {
		return "", "", fmt.Errorf("backup location %q has no bucket and spec.s3.bucket is empty", location)
	}
	return defaultBucket, strings.Trim(trimmed, "/"), nil
}

// UploadDir uploads every file under localDir beneath prefix. commitFile, if
// set, is uploaded last, so its presence marks a complete upload. The
// transfer manager goes multipart for objects past the 5 GiB PutObject limit.
func UploadDir(ctx context.Context, c *s3.Client, bucket, prefix, localDir, commitFile string) error {
	files, err := listFiles(localDir)
	if err != nil {
		return err
	}
	uploader := transfermanager.New(c)
	for rel := range files {
		if rel == commitFile {
			continue
		}
		if err := uploadFile(ctx, uploader, bucket, prefix, localDir, rel); err != nil {
			return err
		}
	}
	if commitFile == "" {
		return nil
	}
	return uploadFile(ctx, uploader, bucket, prefix, localDir, commitFile)
}

func uploadFile(ctx context.Context, u *transfermanager.Client, bucket, prefix, localDir, rel string) error {
	// #nosec G304 -- rel comes from walking a directory this process created.
	f, err := os.Open(filepath.Join(localDir, filepath.FromSlash(rel)))
	if err != nil {
		return fmt.Errorf("failed to open %s: %w", rel, err)
	}
	defer f.Close()
	key := prefix + "/" + rel
	if _, err := u.UploadObject(ctx, &transfermanager.UploadObjectInput{Bucket: &bucket, Key: &key, Body: f}); err != nil {
		return fmt.Errorf("failed to upload s3://%s/%s: %w", bucket, key, err)
	}
	return nil
}

// DownloadPrefix pulls every object under prefix into localDir and returns
// how many were written. Keys are untrusted, so writes go through an *os.Root.
func DownloadPrefix(ctx context.Context, c *s3.Client, bucket, prefix, localDir string) (int, error) {
	root, err := os.OpenRoot(localDir)
	if err != nil {
		return 0, fmt.Errorf("failed to open %s as a root: %w", localDir, err)
	}
	defer root.Close()

	p := strings.TrimSuffix(prefix, "/") + "/"
	count := 0
	err = eachObject(ctx, c, bucket, p, func(key string) error {
		rel, err := sanitizeEntryName(strings.TrimPrefix(key, p))
		if err != nil || rel == "" {
			return err
		}
		if err := downloadObject(ctx, c, root, bucket, key, rel); err != nil {
			return err
		}
		count++
		return nil
	})
	return count, err
}

func eachObject(ctx context.Context, c *s3.Client, bucket, prefix string, fn func(key string) error) error {
	pager := s3.NewListObjectsV2Paginator(c, &s3.ListObjectsV2Input{Bucket: &bucket, Prefix: &prefix})
	for pager.HasMorePages() {
		page, err := pager.NextPage(ctx)
		if err != nil {
			return fmt.Errorf("failed to list s3://%s/%s: %w", bucket, prefix, err)
		}
		for _, obj := range page.Contents {
			if strings.HasSuffix(*obj.Key, "/") {
				continue
			}
			if err := fn(*obj.Key); err != nil {
				return err
			}
		}
	}
	return nil
}

func downloadObject(ctx context.Context, c *s3.Client, root *os.Root, bucket, key, dest string) error {
	resp, err := c.GetObject(ctx, &s3.GetObjectInput{Bucket: &bucket, Key: &key})
	if err != nil {
		return fmt.Errorf("failed to download s3://%s/%s: %w", bucket, key, err)
	}
	defer resp.Body.Close()
	return writeRootFile(root, dest, resp.Body)
}

// DeletePrefix removes every object beneath prefix.
func DeletePrefix(ctx context.Context, c *s3.Client, bucket, prefix string) (int, error) {
	p := strings.TrimSuffix(prefix, "/") + "/"
	pager := s3.NewListObjectsV2Paginator(c, &s3.ListObjectsV2Input{Bucket: &bucket, Prefix: &p})
	deleted := 0
	for pager.HasMorePages() {
		page, err := pager.NextPage(ctx)
		if err != nil {
			return deleted, fmt.Errorf("failed to list s3://%s/%s: %w", bucket, p, err)
		}
		if len(page.Contents) == 0 {
			continue
		}
		ids := make([]types.ObjectIdentifier, 0, len(page.Contents))
		for _, obj := range page.Contents {
			ids = append(ids, types.ObjectIdentifier{Key: obj.Key})
		}
		quiet := true
		out, err := c.DeleteObjects(ctx, &s3.DeleteObjectsInput{
			Bucket: &bucket,
			Delete: &types.Delete{Objects: ids, Quiet: &quiet},
		})
		if err != nil {
			return deleted, fmt.Errorf("failed to delete objects under s3://%s/%s: %w", bucket, p, err)
		}
		if err := rejectedDeletes(out); err != nil {
			return deleted + len(ids) - len(out.Errors), fmt.Errorf("failed to delete objects under s3://%s/%s: %w", bucket, p, err)
		}
		deleted += len(ids)
	}
	return deleted, nil
}

// rejectedDeletes reports the keys a successful DeleteObjects call did not
// delete. Quiet mode omits the deleted keys but still lists the failures.
func rejectedDeletes(out *s3.DeleteObjectsOutput) error {
	if out == nil || len(out.Errors) == 0 {
		return nil
	}
	failed := make([]string, 0, len(out.Errors))
	for _, e := range out.Errors {
		failed = append(failed, fmt.Sprintf("%s (%s: %s)", aws.ToString(e.Key), aws.ToString(e.Code), aws.ToString(e.Message)))
	}
	return fmt.Errorf("%d object(s) were not deleted: %s", len(failed), strings.Join(failed, "; "))
}
