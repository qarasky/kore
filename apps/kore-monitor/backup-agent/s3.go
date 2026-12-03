package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"sort"
	"sync"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
)

// s3ExportWorkers bounds concurrent GETs against one bucket. Objects arrive
// out of order; the exporter restores listing order before touching the
// manifest, so the archive stays deterministic.
const s3ExportWorkers = 8

// S3API is the slice of the S3 client the exporter needs. Tests inject a
// deterministic fake instead of a network endpoint.
type S3API interface {
	ListObjectsV2(ctx context.Context, params *s3.ListObjectsV2Input, optFns ...func(*s3.Options)) (*s3.ListObjectsV2Output, error)
	GetObject(ctx context.Context, params *s3.GetObjectInput, optFns ...func(*s3.Options)) (*s3.GetObjectOutput, error)
	PutObject(ctx context.Context, params *s3.PutObjectInput, optFns ...func(*s3.Options)) (*s3.PutObjectOutput, error)
}

// newS3Client builds the client directly instead of through
// awsconfig.LoadDefaultConfig, which would pull the STS/SSO/IMDS packages
// into the binary and probe ~/.aws for credentials this agent never uses.
func newS3Client(_ context.Context, source S3Source) (S3API, error) {
	credentialsValue, err := loadS3Credentials(source.CredentialsFile)
	if err != nil {
		return nil, err
	}

	return s3.New(s3.Options{
		Region: source.Region,
		Credentials: credentials.NewStaticCredentialsProvider(
			credentialsValue.AccessKeyID,
			credentialsValue.SecretAccessKey,
			"",
		),
		BaseEndpoint: aws.String(source.Endpoint),
		UsePathStyle: true,
		// Garage does not implement the newest AWS checksum trailers. Body
		// integrity is our own SHA-256; let the SDK add checksums only where
		// an operation requires them.
		RequestChecksumCalculation: aws.RequestChecksumCalculationWhenRequired,
		ResponseChecksumValidation: aws.ResponseChecksumValidationWhenRequired,
	}), nil
}

// isMissingObject reports a GET for a key that no longer exists. A missing
// bucket is not a missing object.
func isMissingObject(err error) bool {
	var noSuchKey *types.NoSuchKey
	if errors.As(err, &noSuchKey) {
		return true
	}
	var coded interface{ ErrorCode() string }
	if errors.As(err, &coded) && coded.ErrorCode() != "" {
		switch coded.ErrorCode() {
		case "NoSuchKey", "NotFound":
			return true
		default:
			return false
		}
	}
	var status interface{ HTTPStatusCode() int }
	return errors.As(err, &status) && status.HTTPStatusCode() == 404
}

type s3ObjectJob struct {
	index int
	path  string
	key   string
	etag  string
	size  *int64
}

type s3ObjectResult struct {
	index    int
	key      string
	file     ExportFile
	vanished bool
	err      error
}

// exportBucketInto lists the bucket with explicit pagination and streams every
// object into the spool through a bounded worker pool. Keys are copied
// verbatim into generated archive files; no key is ever used as a filesystem
// path. Generated paths and manifest entries keep listing order regardless of
// which GET finishes first.
func exportBucketInto(ctx context.Context, source S3Source, spool *Spool, state *exportState, client S3API) error {
	exportCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	jobs := make(chan s3ObjectJob)
	results := make(chan s3ObjectResult)

	var workers sync.WaitGroup
	for worker := 0; worker < s3ExportWorkers; worker++ {
		workers.Add(1)
		go func() {
			defer workers.Done()
			buffer := make([]byte, ioBufferBytes)
			for job := range jobs {
				result := readBucketObject(exportCtx, source, spool, client, job, buffer)
				if result.err != nil {
					cancel()
				}
				results <- result
			}
		}()
	}
	go func() {
		workers.Wait()
		close(results)
	}()

	listErr := make(chan error, 1)
	go func() {
		err := listBucketObjects(exportCtx, source, state, client, jobs)
		if err != nil {
			cancel()
		}
		listErr <- err
	}()

	var completed []s3ObjectResult
	var firstErr error
	for result := range results {
		if firstErr != nil {
			if !result.vanished && result.file.Path != "" {
				_ = spool.Remove(result.file.Path)
			}
			continue
		}
		if result.err != nil {
			firstErr = result.err
			cancel()
			continue
		}
		completed = append(completed, result)
	}
	if err := <-listErr; err != nil && firstErr == nil {
		firstErr = err
		cancel()
	}
	if firstErr != nil {
		// A failed export keeps nothing: the caller cleans the spool anyway,
		// but releasing these bytes here keeps the cap accounting exact for
		// callers that reuse the spool after an error.
		for _, result := range completed {
			if !result.vanished {
				_ = spool.Remove(result.file.Path)
			}
		}
		return firstErr
	}

	sort.Slice(completed, func(left, right int) bool {
		return completed[left].index < completed[right].index
	})
	for _, result := range completed {
		if result.vanished {
			state.addVanished(source.Bucket, result.key)
			continue
		}
		state.addFile(result.file)
	}
	return nil
}

// listBucketObjects assigns each listed key its archive path in listing
// order, then hands it to a worker. Only this goroutine touches the export
// state's path counter.
func listBucketObjects(ctx context.Context, source S3Source, state *exportState, client S3API, jobs chan<- s3ObjectJob) error {
	defer close(jobs)

	paginator := s3.NewListObjectsV2Paginator(client, &s3.ListObjectsV2Input{
		Bucket: aws.String(source.Bucket),
	})
	index := 0
	for paginator.HasMorePages() {
		page, err := paginator.NextPage(ctx)
		if err != nil {
			return fmt.Errorf("list bucket %q failed", source.Bucket)
		}
		for _, object := range page.Contents {
			key := aws.ToString(object.Key)
			if key == "" {
				return fmt.Errorf("bucket %q contains an empty key", source.Bucket)
			}
			job := s3ObjectJob{
				index: index,
				path:  state.objectPath(),
				key:   key,
				size:  object.Size,
			}
			if object.ETag != nil && *object.ETag != "" {
				job.etag = *object.ETag
			}
			select {
			case jobs <- job:
			case <-ctx.Done():
				return ctx.Err()
			}
			index++
		}
	}
	return nil
}

func readBucketObject(ctx context.Context, source S3Source, spool *Spool, client S3API, job s3ObjectJob, buffer []byte) s3ObjectResult {
	result := s3ObjectResult{index: job.index, key: job.key}

	input := &s3.GetObjectInput{
		Bucket: aws.String(source.Bucket),
		Key:    aws.String(job.key),
	}
	if job.etag != "" {
		input.IfMatch = aws.String(job.etag)
	}

	output, err := client.GetObject(ctx, input)
	if err != nil {
		if isMissingObject(err) {
			// Deleted after listing: record it and keep going. A changed
			// object (412) still fails explicitly.
			result.vanished = true
			return result
		}
		result.err = fmt.Errorf("read object in bucket %q failed", source.Bucket)
		return result
	}

	writer, err := spool.Create(job.path)
	if err != nil {
		_ = output.Body.Close()
		result.err = err
		return result
	}

	written, copyErr := io.CopyBuffer(writer, output.Body, buffer)
	closeBodyErr := output.Body.Close()
	closeErr := writer.Close()
	if copyErr != nil || closeBodyErr != nil {
		_ = spool.Remove(job.path)
		if errors.Is(copyErr, ErrSpoolLimit) {
			result.err = copyErr
		} else {
			result.err = fmt.Errorf("read object in bucket %q failed", source.Bucket)
		}
		return result
	}
	if closeErr != nil {
		_ = spool.Remove(job.path)
		if errors.Is(closeErr, ErrSpoolLimit) {
			result.err = closeErr
		} else {
			result.err = fmt.Errorf("store object from bucket %q failed", source.Bucket)
		}
		return result
	}

	if output.ContentLength != nil && *output.ContentLength != written {
		_ = spool.Remove(job.path)
		result.err = fmt.Errorf("object in bucket %q changed while reading", source.Bucket)
		return result
	}
	if job.size != nil && *job.size != written {
		_ = spool.Remove(job.path)
		result.err = fmt.Errorf("object in bucket %q changed while reading", source.Bucket)
		return result
	}
	if job.etag != "" && output.ETag != nil && job.etag != *output.ETag {
		_ = spool.Remove(job.path)
		result.err = fmt.Errorf("object in bucket %q changed while reading", source.Bucket)
		return result
	}

	result.file = ExportFile{
		Path:        job.path,
		SourcePath:  spoolPath(spool, job.path),
		Kind:        kindObject,
		Bucket:      source.Bucket,
		Key:         job.key,
		ContentType: aws.ToString(output.ContentType),
	}
	return result
}
