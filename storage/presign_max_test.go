package storage

import (
	"context"
	"errors"
	"net/url"
	"strings"
	"testing"
	"time"
)

func TestPresignPutMaxSignsTheLength(t *testing.T) {
	c, err := newClient(Credential{
		Bucket: "bucket", Region: "region", Prefix: "apps/app/mod/",
		CDNBase: "https://cdn.example", AccessKeyID: "key", SecretAccessKey: "secret",
	}, "", "")
	if err != nil {
		t.Fatal(err)
	}
	signedHeaders := func(raw string, err error) string {
		t.Helper()
		if err != nil {
			t.Fatalf("presign: %v", err)
		}
		u, err := url.Parse(raw)
		if err != nil {
			t.Fatal(err)
		}
		return u.Query().Get("X-Amz-SignedHeaders")
	}
	ctx := context.Background()

	signed := signedHeaders(c.PresignPutMax(ctx, "icon.png", "image/png", 1024, 1024, time.Minute))
	if !strings.Contains(signed, "content-length") || !strings.Contains(signed, "content-type") {
		t.Fatalf("X-Amz-SignedHeaders = %q, want content-length and content-type", signed)
	}
	if signed := signedHeaders(c.PresignPut(ctx, "icon.png", "image/png", time.Minute)); strings.Contains(signed, "content-length") {
		t.Fatalf("PresignPut signed %q; it must keep taking any length", signed)
	}

	for _, size := range []int64{0, -1, 1025} {
		if _, err := c.PresignPutMax(ctx, "icon.png", "image/png", size, 1024, time.Minute); !errors.Is(err, ErrUploadSize) {
			t.Errorf("PresignPutMax(size=%d) = %v, want ErrUploadSize", size, err)
		}
	}
}
