package stream

import (
	"encoding/json"
	"os"

	"github.com/SafwanS143/garaged/device/live/internal/kvs"
)

// loadChannel returns the cached channel if it's for this name and region.
// The cache holds no secrets: an ARN and two endpoint URLs.
func loadChannel(path, name, region string) *kvs.Channel {
	if path == "" {
		return nil
	}
	b, err := os.ReadFile(path)
	if err != nil {
		return nil
	}
	var ch kvs.Channel
	if json.Unmarshal(b, &ch) != nil || ch.Name != name || ch.Region != region || ch.ARN == "" || ch.WSS == "" || ch.HTTPS == "" {
		return nil
	}
	return &ch
}

func saveChannel(path string, ch *kvs.Channel) {
	if path == "" {
		return
	}
	b, _ := json.Marshal(ch)
	tmp := path + ".tmp"
	if os.WriteFile(tmp, b, 0o640) == nil {
		_ = os.Rename(tmp, path)
	}
}
