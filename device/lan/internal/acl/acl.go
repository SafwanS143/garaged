// Package acl reads the LAN allow-list: who may use the garage over home
// Wi-Fi, and their LAN passkeys' public keys.
//
// The list starts in the cloud. The API Lambda publishes it, retained, on
// garage/door-1/config whenever it changes and once a day; garaged receives
// it (the Pi's IoT policy lets it subscribe there but not publish) and saves
// it atomically to a file that garaged-lan can read but not write. garaged
// also decides whether it's too old to trust (lan_acl_max_age_s, counted
// from uptime, not the clock): see the status call in package garaged.
package acl

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"regexp"
	"sync"
	"time"
)

// Version is the list format this code understands.
const Version = 1

// MaxSize is the largest file read: a few people with a few keys each is
// a few KB.
const MaxSize = 256 << 10

// Key is one LAN passkey.
type Key struct {
	ID    string `json:"id"`   // credential id, base64url
	SPKI  string `json:"spki"` // public key, SubjectPublicKeyInfo DER, base64url
	Label string `json:"label"`
}

// Person is someone on the list. Removed people aren't on it at all.
type Person struct {
	Sub    string `json:"sub"`
	Name   string `json:"name"`
	Role   string `json:"role"`   // "admin" or "family"
	Status string `json:"status"` // "active" or "restricted"
	Keys   []Key  `json:"keys"`
}

// List is the whole allow-list, as the cloud published it.
type List struct {
	V           int      `json:"v"`
	Door        string   `json:"door"`
	RPID        string   `json:"rp_id"`  // the app's host name: the passkeys' relying party
	Origin      string   `json:"origin"` // the app's origin, e.g. https://<rp_id>
	PublishedAt float64  `json:"published_at"`
	People      []Person `json:"people"`
}

// ErrNoList means there's no list on the Pi yet.
var ErrNoList = errors.New("acl: no allow-list on the garage yet")

// Parse checks and decodes a list.
func Parse(b []byte) (*List, error) {
	var l List
	if err := json.Unmarshal(b, &l); err != nil {
		return nil, fmt.Errorf("acl: %w", err)
	}
	if l.V != Version {
		return nil, fmt.Errorf("acl: version %d, want %d", l.V, Version)
	}
	if l.RPID == "" || !originOK(l.RPID, l.Origin) {
		return nil, errors.New("acl: rp_id and origin must be set, origin https://<rp_id>")
	}
	for _, p := range l.People {
		if p.Sub == "" || p.Name == "" {
			return nil, errors.New("acl: a person without sub or name")
		}
		for _, k := range p.Keys {
			if _, err := base64.RawURLEncoding.DecodeString(k.ID); err != nil || k.ID == "" {
				return nil, fmt.Errorf("acl: bad key id for %s", p.Name)
			}
			if _, err := base64.RawURLEncoding.DecodeString(k.SPKI); err != nil || k.SPKI == "" {
				return nil, fmt.Errorf("acl: bad public key for %s", p.Name)
			}
		}
	}
	return &l, nil
}

var localhost = regexp.MustCompile(`^http://localhost(:[0-9]{1,5})?$`)

// originOK: the app's origin is https://<rp_id>. WebAuthn also allows plain
// http on localhost, which only a test on one machine uses.
func originOK(rp, origin string) bool {
	return origin == "https://"+rp || (rp == "localhost" && localhost.MatchString(origin))
}

// Find returns the person holding the key with this credential id.
func (l *List) Find(credID string) (*Person, *Key) {
	for i := range l.People {
		p := &l.People[i]
		for j := range p.Keys {
			if p.Keys[j].ID == credID {
				return p, &p.Keys[j]
			}
		}
	}
	return nil, nil
}

// File is a list on disk, read again whenever it changes.
type File struct {
	Path string

	mu    sync.Mutex
	mtime time.Time
	size  int64
	list  *List
	err   error
}

// Get returns the current list. A file that can't be read or parsed is an
// error: nobody gets in on a half-written or tampered list.
func (f *File) Get() (*List, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	st, err := os.Stat(f.Path)
	if errors.Is(err, os.ErrNotExist) {
		f.list, f.err, f.mtime = nil, ErrNoList, time.Time{}
		return nil, ErrNoList
	}
	if err != nil {
		return nil, err
	}
	if f.list != nil || f.err != nil {
		if st.ModTime().Equal(f.mtime) && st.Size() == f.size {
			return f.list, f.err
		}
	}
	f.mtime, f.size = st.ModTime(), st.Size()
	if st.Size() > MaxSize {
		f.list, f.err = nil, errors.New("acl: file too big")
		return nil, f.err
	}
	b, err := os.ReadFile(f.Path)
	if err != nil {
		return nil, err
	}
	f.list, f.err = Parse(b)
	return f.list, f.err
}
