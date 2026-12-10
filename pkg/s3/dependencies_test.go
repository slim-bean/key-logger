package s3_test

import (
	"bytes"
	"context"
	"crypto/md5"
	"crypto/sha256"
	"encoding/base64"
	"fmt"
	"hash"
	"io"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	md5simd "github.com/minio/md5-simd"
	"github.com/minio/minio-go/v7"
	"github.com/minio/minio-go/v7/pkg/credentials"
	sha256simd "github.com/minio/sha256-simd"
)

// Concurrent independent object checksums exercise scalar, SIMD lane scheduling,
// partial blocks, repeated Sum calls, and reset/reuse without uploading anything.
func TestObjectChecksumsConcurrent(t *testing.T) {
	server := md5simd.NewServer()
	defer server.Close()
	var wg sync.WaitGroup
	start := make(chan struct{})
	for worker := 0; worker < 20; worker++ {
		wg.Add(1)
		go func(worker int) {
			defer wg.Done()
			<-start
			m := server.NewHash()
			defer m.Close()
			for _, size := range []int{0, 1, 55, 56, 63, 64, 65, 32767, 32768, 32769, 65537} {
				data := bytes.Repeat([]byte{byte(worker + 1)}, size)
				wantMD5 := md5.Sum(data)
				checkObjectHash(t, m, data, wantMD5[:])
				h := sha256simd.New()
				want := sha256.Sum256(data)
				checkObjectHash(t, h, data, want[:])
			}
		}(worker)
	}
	close(start)
	wg.Wait()
}

func checkObjectHash(t *testing.T, h hash.Hash, data, want []byte) {
	t.Helper()
	h.Reset()
	for offset := 0; offset < len(data); {
		end := offset + 67
		if end > len(data) {
			end = len(data)
		}
		if n, err := h.Write(data[offset:end]); err != nil || n != end-offset {
			t.Errorf("checksum write n=%d err=%v", n, err)
			return
		}
		offset = end
	}
	// Sum must preserve both its caller's prefix and the live digest state.
	prefix := []byte("prefix:")
	got := h.Sum(append([]byte(nil), prefix...))
	if !bytes.Equal(got, append(prefix, want...)) || !bytes.Equal(h.Sum(nil), want) {
		t.Errorf("checksum mismatch for %d bytes", len(data))
	}
	suffix := []byte("tail")
	h.Write(suffix)
	all := append(append([]byte(nil), data...), suffix...)
	var expected []byte
	if h.Size() == md5.Size {
		sum := md5.Sum(all)
		expected = sum[:]
	} else {
		sum := sha256.Sum256(all)
		expected = sum[:]
	}
	if !bytes.Equal(h.Sum(nil), expected) {
		t.Errorf("Sum mutated live checksum for %d bytes", len(data))
	}
}

type objectTransport func(*http.Request) (*http.Response, error)

func (f objectTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// Use the real SDK PutObject path, with a completely in-memory transport and
// synthetic credentials. Verify checksum and payload at the S3 wire boundary.
func TestSDKObjectUploadChecksum(t *testing.T) {
	server := md5simd.NewServer()
	defer server.Close()
	payload := bytes.Repeat([]byte("synthetic-image\x00\xff"), 4097)
	want := md5.Sum(payload)
	calls := 0
	client, err := minio.New("synthetic.invalid", &minio.Options{
		Secure: true, Region: "us-east-1",
		Creds:     credentials.NewStaticV4("synthetic", "synthetic-not-a-secret", ""),
		CustomMD5: server.NewHash,
		Transport: objectTransport(func(r *http.Request) (*http.Response, error) {
			calls++
			if r.Method != http.MethodPut || r.URL.Host != "synthetic.invalid" || r.URL.Path != "/synthetic-bucket/image.jpg" {
				return nil, fmt.Errorf("unexpected synthetic request: %s %s", r.Method, r.URL)
			}
			body, err := io.ReadAll(r.Body)
			if err != nil {
				return nil, err
			}
			if !bytes.Equal(body, payload) || r.ContentLength != int64(len(payload)) {
				return nil, fmt.Errorf("payload corrupted")
			}
			if r.Header.Get("Content-Md5") != base64.StdEncoding.EncodeToString(want[:]) {
				return nil, fmt.Errorf("incorrect object MD5")
			}
			if !strings.HasPrefix(r.Header.Get("Authorization"), "AWS4-HMAC-SHA256 ") {
				return nil, fmt.Errorf("missing synthetic signature")
			}
			return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Etag": {"\"synthetic-etag\""}}, Body: io.NopCloser(strings.NewReader("")), Request: r}, nil
		}),
	})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	result, err := client.PutObject(ctx, "synthetic-bucket", "image.jpg", bytes.NewReader(payload), int64(len(payload)), minio.PutObjectOptions{DisableMultipart: true, SendContentMd5: true, ContentType: "image/jpeg"})
	if err != nil {
		t.Fatal(err)
	}
	if calls != 1 || result.Size != int64(len(payload)) || result.ETag != "synthetic-etag" {
		t.Fatalf("upload result=%+v calls=%d", result, calls)
	}
}
