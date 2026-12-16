package kvs

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
)

type countingProvider struct {
	n   int
	exp time.Time
}

func (c *countingProvider) Retrieve(context.Context) (aws.Credentials, error) {
	c.n++
	return aws.Credentials{AccessKeyID: "AKID", SecretAccessKey: "s", SessionToken: "t", CanExpire: true, Expires: c.exp}, nil
}

func TestFileCache(t *testing.T) {
	now := time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC)
	inner := &countingProvider{exp: now.Add(time.Hour)}
	path := filepath.Join(t.TempDir(), "creds.json")
	fc := &FileCache{Path: path, Inner: inner, Now: func() time.Time { return now }}

	for range 3 {
		c, err := fc.Retrieve(context.Background())
		if err != nil || c.AccessKeyID != "AKID" || !c.Expires.Equal(now.Add(time.Hour)) {
			t.Fatalf("%+v %v", c, err)
		}
	}
	if inner.n != 1 {
		t.Fatalf("provider called %d times, want 1", inner.n)
	}
	if st, _ := os.Stat(path); runtime.GOOS != "windows" && st.Mode().Perm() != 0o600 {
		t.Fatalf("cache file mode %v", st.Mode().Perm())
	}
	// Under five minutes left: fetch new ones.
	now = now.Add(56 * time.Minute)
	inner.exp = now.Add(time.Hour)
	if _, err := fc.Retrieve(context.Background()); err != nil || inner.n != 2 {
		t.Fatalf("expired cache reused (calls %d, err %v)", inner.n, err)
	}
}
