package api

import (
	"context"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/credentials"
)

// Signs real URLs offline with made-up credentials: checks what the Pi will
// be handed, not that S3 accepts it (the bench test does that).
func TestPresignedURLs(t *testing.T) {
	cfg := aws.Config{
		Region:      "ca-central-1",
		Credentials: credentials.NewStaticCredentialsProvider("AKIDEXAMPLE", "secret", "session-token"),
	}
	p := NewS3Photos(cfg, "garaged-snapshots-123")

	put, err := p.UploadURL(context.Background(), "door-1/s-1.jpg", time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	u, _ := url.Parse(put)
	q := u.Query()
	if u.Scheme != "https" || !strings.HasSuffix(u.Host, ".amazonaws.com") || u.Path != "/door-1/s-1.jpg" {
		t.Fatalf("url %s", put)
	}
	if q.Get("X-Amz-Expires") != "60" || q.Get("X-Amz-Security-Token") != "session-token" {
		t.Fatalf("query %v", q)
	}
	// The Pi sends Content-Type: image/jpeg and nothing else.
	if signed := q.Get("X-Amz-SignedHeaders"); signed != "content-type;host" {
		t.Fatalf("signed headers %q", signed)
	}
	for k := range q {
		if strings.Contains(strings.ToLower(k), "checksum") {
			t.Fatalf("presigned PUT carries %s; the Pi's upload would fail", k)
		}
	}
	// Short enough for the Pi's 8 KB message limit, with room to spare.
	if len(put) > 4096 {
		t.Fatalf("url is %d bytes", len(put))
	}

	get, err := p.ViewURL(context.Background(), "door-1/s-1.jpg", time.Minute)
	if err != nil || !strings.Contains(get, "/door-1/s-1.jpg?") || !strings.Contains(get, "X-Amz-Expires=60") {
		t.Fatalf("get %q %v", get, err)
	}
}
