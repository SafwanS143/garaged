package kvs

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
)

// IoTCredentials gets short-lived AWS credentials from the AWS IoT
// credentials provider, authenticating with the device's own X.509
// certificate (the one it already uses for MQTT). No AWS keys live on the
// Pi: the role alias decides which IAM role it gets, and that role may only
// use this thing's signalling channel.
type IoTCredentials struct {
	Endpoint  string // xxxx.credentials.iot.<region>.amazonaws.com
	RoleAlias string
	ThingName string
	Client    *http.Client
}

// NewIoTCredentials builds the mutual-TLS client from the device's
// certificate, key and the Amazon root CA.
func NewIoTCredentials(endpoint, roleAlias, thing, certFile, keyFile, caFile string) (*IoTCredentials, error) {
	cert, err := tls.LoadX509KeyPair(certFile, keyFile)
	if err != nil {
		return nil, fmt.Errorf("device certificate: %w", err)
	}
	roots, err := x509.SystemCertPool()
	if err != nil || roots == nil {
		roots = x509.NewCertPool()
	}
	if caFile != "" {
		pem, err := os.ReadFile(caFile)
		if err != nil {
			return nil, fmt.Errorf("CA file: %w", err)
		}
		roots.AppendCertsFromPEM(pem)
	}
	tr := &http.Transport{
		DialContext:         Dial4,
		TLSClientConfig:     &tls.Config{Certificates: []tls.Certificate{cert}, RootCAs: roots, MinVersion: tls.VersionTLS12},
		TLSHandshakeTimeout: 10 * time.Second,
	}
	return &IoTCredentials{
		Endpoint: endpoint, RoleAlias: roleAlias, ThingName: thing,
		Client: &http.Client{Transport: tr, Timeout: 15 * time.Second},
	}, nil
}

type iotCredsResponse struct {
	Credentials struct {
		AccessKeyID     string `json:"accessKeyId"`
		SecretAccessKey string `json:"secretAccessKey"`
		SessionToken    string `json:"sessionToken"`
		Expiration      string `json:"expiration"`
	} `json:"credentials"`
}

// Retrieve implements aws.CredentialsProvider. Wrap it in
// aws.NewCredentialsCache so it is only called when the last ones expire.
func (p *IoTCredentials) Retrieve(ctx context.Context) (aws.Credentials, error) {
	url := "https://" + p.Endpoint + "/role-aliases/" + p.RoleAlias + "/credentials"
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return aws.Credentials{}, err
	}
	req.Header.Set("x-amzn-iot-thingname", p.ThingName)
	resp, err := p.Client.Do(req)
	if err != nil {
		return aws.Credentials{}, fmt.Errorf("IoT credentials provider: %w", err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	if resp.StatusCode != http.StatusOK {
		// 403: the IoT policy lacks iot:AssumeRoleWithCertificate, or the
		// role's trust policy doesn't allow credentials.iot.amazonaws.com.
		return aws.Credentials{}, fmt.Errorf("IoT credentials provider said %s: %.200s", resp.Status, body)
	}
	var out iotCredsResponse
	if err := json.Unmarshal(body, &out); err != nil {
		return aws.Credentials{}, fmt.Errorf("IoT credentials provider: %w", err)
	}
	c := out.Credentials
	exp, err := time.Parse(time.RFC3339, c.Expiration)
	if err != nil {
		return aws.Credentials{}, fmt.Errorf("IoT credentials provider: bad expiration %q", c.Expiration)
	}
	return aws.Credentials{
		AccessKeyID: c.AccessKeyID, SecretAccessKey: c.SecretAccessKey, SessionToken: c.SessionToken,
		CanExpire: true, Expires: exp, Source: "IoTCredentialsProvider",
	}, nil
}

// FileCache keeps credentials from Inner in a file (mode 0600) and reuses
// them while they have more than five minutes left, so a viewing that starts
// soon after the last one skips the credentials provider's mutual-TLS round
// trip (0.4-1.5 s on the garage Wi-Fi). They are short-lived and can only be
// the master of this device's own channel; the device key next to them can
// do far more.
type FileCache struct {
	Path  string
	Inner aws.CredentialsProvider
	Now   func() time.Time
}

type cachedCreds struct {
	AccessKeyID     string    `json:"access_key_id"`
	SecretAccessKey string    `json:"secret_access_key"`
	SessionToken    string    `json:"session_token"`
	Expires         time.Time `json:"expires"`
}

func (f *FileCache) Retrieve(ctx context.Context) (aws.Credentials, error) {
	now := time.Now
	if f.Now != nil {
		now = f.Now
	}
	if b, err := os.ReadFile(f.Path); err == nil {
		var c cachedCreds
		if json.Unmarshal(b, &c) == nil && c.AccessKeyID != "" && c.Expires.After(now().Add(5*time.Minute)) {
			return aws.Credentials{
				AccessKeyID: c.AccessKeyID, SecretAccessKey: c.SecretAccessKey, SessionToken: c.SessionToken,
				CanExpire: true, Expires: c.Expires, Source: "IoTCredentialsProvider (cached)",
			}, nil
		}
	}
	creds, err := f.Inner.Retrieve(ctx)
	if err != nil {
		return creds, err
	}
	b, _ := json.Marshal(cachedCreds{creds.AccessKeyID, creds.SecretAccessKey, creds.SessionToken, creds.Expires})
	tmp := f.Path + ".tmp"
	if os.WriteFile(tmp, b, 0o600) == nil {
		_ = os.Rename(tmp, f.Path)
	}
	return creds, nil
}
