package api

import (
	"context"
	"sync"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/ssm"
)

// SSMKey loads the VAPID private key from a SecureString parameter the first
// time it's needed, and keeps it for the life of the container. A failed
// load isn't kept, so the next request tries again. It's read lazily, not at
// cold start, so a door command never waits for it.
type SSMKey struct {
	Client *ssm.Client
	Name   string // e.g. /garaged/vapid-private-key

	mu  sync.Mutex
	key *VAPIDKey
}

// Get returns the key.
func (k *SSMKey) Get(ctx context.Context) (*VAPIDKey, error) {
	k.mu.Lock()
	defer k.mu.Unlock()
	if k.key != nil {
		return k.key, nil
	}
	out, err := k.Client.GetParameter(ctx, &ssm.GetParameterInput{Name: &k.Name, WithDecryption: aws.Bool(true)})
	if err != nil {
		return nil, err
	}
	key, err := ParseVAPIDKey(aws.ToString(out.Parameter.Value))
	if err != nil {
		return nil, err
	}
	k.key = key
	return key, nil
}
