// Command garaged-live is the Pi's live-video helper. garaged starts it when
// someone opens live view and stops it (closes stdin) when they're done.
//
// It is the master of the door's Kinesis Video Streams signalling channel:
// it connects out to KVS (nothing connects in to the Pi), answers each
// phone's WebRTC offer, and sends the H.264 frames garaged writes to its
// stdin to every connected phone, peer to peer when the networks allow it
// and through KVS's TURN relay when they don't.
//
// AWS credentials come from the AWS IoT credentials provider using the
// device certificate garaged already has, so the Pi stores no AWS keys:
//
//	garaged-live -region ca-central-1 -channel garage-door-1 \
//	    -credentials-endpoint xxxx.credentials.iot.ca-central-1.amazonaws.com \
//	    -role-alias garage-door-1-live -thing garage-door-1 \
//	    -cert device.crt -key device.key -ca AmazonRootCA1.pem
//
// On a laptop, -profile uses a normal AWS profile instead (for testing).
package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"io"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"sync"
	"syscall"

	"github.com/aws/aws-sdk-go-v2/aws"
	awshttp "github.com/aws/aws-sdk-go-v2/aws/transport/http"
	"github.com/aws/aws-sdk-go-v2/config"

	"github.com/SafwanS143/garaged/device/live/internal/kvs"
	"github.com/SafwanS143/garaged/device/live/internal/stream"
)

func main() {
	var (
		region   = flag.String("region", "ca-central-1", "AWS region")
		channel  = flag.String("channel", "garage-door-1", "KVS signalling channel name")
		credsEP  = flag.String("credentials-endpoint", "", "AWS IoT credentials provider endpoint")
		alias    = flag.String("role-alias", "", "IoT role alias")
		thing    = flag.String("thing", "garage-door-1", "IoT thing name")
		certFile = flag.String("cert", "/etc/garaged/certs/device.crt", "device certificate")
		keyFile  = flag.String("key", "/etc/garaged/certs/device.key", "device private key")
		caFile   = flag.String("ca", "/etc/garaged/certs/AmazonRootCA1.pem", "Amazon root CA")
		cache    = flag.String("cache", "", "file to cache the channel's ARN and endpoints in; short-lived AWS credentials are cached beside it")
		profile  = flag.String("profile", "", "use this AWS profile instead of the IoT credentials provider (testing)")
		debug    = flag.Bool("debug", false, "debug logging")
	)
	flag.Parse()

	level := slog.LevelInfo
	if *debug {
		level = slog.LevelDebug
	}
	// stderr goes to garaged's journal; under systemd the journal adds timestamps.
	log := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{
		Level: level,
		ReplaceAttr: func(_ []string, a slog.Attr) slog.Attr {
			if a.Key == slog.TimeKey && os.Getenv("INVOCATION_ID") != "" {
				return slog.Attr{}
			}
			return a
		},
	})).With("component", "live")

	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()

	awsCfg, forget, err := loadAWS(ctx, *region, *profile, *credsEP, *alias, *thing, *certFile, *keyFile, *caFile, *cache)
	if err != nil {
		log.Error("AWS setup failed", "err", err)
		os.Exit(1)
	}

	events := newEventWriter(os.Stdout)
	m := &stream.Master{AWS: awsCfg, Channel: *channel, Cache: *cache, ForgetCredentials: forget, Log: log, Event: events.write}
	if err := m.Init(); err != nil {
		log.Error("WebRTC setup failed", "err", err)
		os.Exit(1)
	}

	// Frames from garaged. EOF (garaged closed the pipe) means stop.
	go func() {
		defer cancel()
		fr := stream.NewFrameReader(bufio.NewReaderSize(os.Stdin, 256<<10))
		for {
			f, d, err := fr.Next()
			if err != nil {
				if !errors.Is(err, io.EOF) {
					log.Error("reading frames", "err", err)
				}
				return
			}
			m.WriteFrame(f, d)
		}
	}()

	log.Info("starting", "channel", *channel, "region", *region)
	_ = m.Run(ctx)
	log.Info("stopped")
}

func loadAWS(ctx context.Context, region, profile, credsEP, alias, thing, cert, key, ca, cache string) (aws.Config, func(), error) {
	httpClient := awshttp.NewBuildableClient().WithTransportOptions(func(t *http.Transport) {
		t.DialContext = kvs.Dial4
	})
	opts := []func(*config.LoadOptions) error{config.WithRegion(region), config.WithHTTPClient(httpClient)}
	var forget func()
	if profile != "" {
		opts = append(opts, config.WithSharedConfigProfile(profile))
	} else {
		if credsEP == "" || alias == "" {
			return aws.Config{}, nil, errors.New("-credentials-endpoint and -role-alias are required (or -profile)")
		}
		p, err := kvs.NewIoTCredentials(credsEP, alias, thing, cert, key, ca)
		if err != nil {
			return aws.Config{}, nil, err
		}
		var provider aws.CredentialsProvider = p
		file := ""
		if cache != "" {
			// Next to the channel cache: <dir>/live-credentials.json, mode 0600.
			file = filepath.Join(filepath.Dir(cache), "live-credentials.json")
			provider = &kvs.FileCache{Path: file, Inner: p}
		}
		mem := aws.NewCredentialsCache(provider)
		forget = func() {
			mem.Invalidate()
			if file != "" {
				_ = os.Remove(file)
			}
		}
		opts = append(opts, config.WithCredentialsProvider(mem))
	}
	cfg, err := config.LoadDefaultConfig(ctx, opts...)
	return cfg, forget, err
}

// eventWriter writes one JSON object per line to garaged.
type eventWriter struct {
	mu sync.Mutex
	w  io.Writer
}

func newEventWriter(w io.Writer) *eventWriter { return &eventWriter{w: w} }

func (e *eventWriter) write(name string, fields map[string]any) {
	doc := map[string]any{"event": name}
	for k, v := range fields {
		doc[k] = v
	}
	b, _ := json.Marshal(doc)
	e.mu.Lock()
	defer e.mu.Unlock()
	_, _ = e.w.Write(append(b, '\n'))
}
