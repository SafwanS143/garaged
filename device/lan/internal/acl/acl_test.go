package acl

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"
)

const good = `{"v":1,"door":"1","rp_id":"x.cloudfront.net","origin":"https://x.cloudfront.net","published_at":1,
 "people":[{"sub":"s1","name":"Mom","role":"family","status":"active","keys":[{"id":"a2V5","spki":"c3BraQ","label":"iPhone"}]}]}`

func TestParse(t *testing.T) {
	l, err := Parse([]byte(good))
	if err != nil {
		t.Fatal(err)
	}
	if p, k := l.Find("a2V5"); p == nil || p.Name != "Mom" || k.Label != "iPhone" {
		t.Fatalf("Find: %v %v", p, k)
	}
	if p, _ := l.Find("bm9wZQ"); p != nil {
		t.Fatal("found a key that isn't there")
	}
	bad := map[string]string{
		"not JSON":   `{`,
		"version":    `{"v":2,"rp_id":"x","origin":"https://x"}`,
		"origin":     `{"v":1,"rp_id":"x","origin":"https://evil"}`,
		"no rp":      `{"v":1}`,
		"no name":    `{"v":1,"rp_id":"x","origin":"https://x","people":[{"sub":"s"}]}`,
		"bad key":    `{"v":1,"rp_id":"x","origin":"https://x","people":[{"sub":"s","name":"n","keys":[{"id":"!!","spki":"c3BraQ"}]}]}`,
		"empty spki": `{"v":1,"rp_id":"x","origin":"https://x","people":[{"sub":"s","name":"n","keys":[{"id":"a2V5","spki":""}]}]}`,
	}
	for name, b := range bad {
		if _, err := Parse([]byte(b)); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

func TestFileReloadsWhenChanged(t *testing.T) {
	path := filepath.Join(t.TempDir(), "acl.json")
	f := &File{Path: path}
	if _, err := f.Get(); !errors.Is(err, ErrNoList) {
		t.Fatalf("no file: %v", err)
	}
	if err := os.WriteFile(path, []byte(good), 0o640); err != nil {
		t.Fatal(err)
	}
	l, err := f.Get()
	if err != nil || len(l.People) != 1 {
		t.Fatalf("first read: %v %v", l, err)
	}
	// A broken write is refused, not ignored in favour of the old list.
	if err := os.WriteFile(path, []byte(`{"v":1`), 0o640); err != nil {
		t.Fatal(err)
	}
	later := time.Now().Add(2 * time.Second)
	_ = os.Chtimes(path, later, later)
	if _, err := f.Get(); err == nil {
		t.Fatal("a broken list was accepted")
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if _, err := f.Get(); !errors.Is(err, ErrNoList) {
		t.Fatalf("removed: %v", err)
	}
}
