package api

import (
	"strconv"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb/types"
)

func reasons(codes ...string) []types.CancellationReason {
	out := make([]types.CancellationReason, len(codes))
	for i, c := range codes {
		out[i] = types.CancellationReason{Code: aws.String(c)}
	}
	return out
}

func TestLimitFromCancel(t *testing.T) {
	now := time.Date(2026, 12, 10, 18, 59, 30, 0, time.UTC)
	limit := &Limit{Door: "1", Now: now, Cooldown: 3 * time.Second, HourlyMax: 20}

	// Cooldown: retry when the last command's 3 s are up.
	r := reasons("ConditionalCheckFailed", "None", "None")
	r[0].Item = map[string]types.AttributeValue{
		"at_ms": &types.AttributeValueMemberN{Value: strconv.FormatInt(now.Add(-1*time.Second).UnixMilli(), 10)},
	}
	if got := limitFromCancel(r, limit); got == nil || got.Rule != "cooldown" || got.RetryAfter != 2*time.Second {
		t.Errorf("cooldown: got %+v, want retry in 2 s", got)
	}

	// Hourly: retry at the top of the next hour.
	if got := limitFromCancel(reasons("None", "ConditionalCheckFailed", "None"), limit); got == nil || got.Rule != "hourly" || got.RetryAfter != 30*time.Second {
		t.Errorf("hourly: got %+v, want retry in 30 s", got)
	}

	// Two taps at once: the loser is a cooldown.
	if got := limitFromCancel(reasons("TransactionConflict", "None", "None"), limit); got == nil || got.Rule != "cooldown" {
		t.Errorf("conflict: got %+v, want cooldown", got)
	}

	// The audit put failing is a real error, not a limit.
	if got := limitFromCancel(reasons("None", "None", "ConditionalCheckFailed"), limit); got != nil {
		t.Errorf("audit clash: got %+v, want nil", got)
	}
}

func TestHourKeyChangesOnTheHour(t *testing.T) {
	a, _ := hourKey("1", time.Date(2026, 12, 10, 18, 59, 59, 0, time.UTC))
	b, _ := hourKey("1", time.Date(2026, 12, 10, 19, 0, 0, 0, time.UTC))
	if a == b {
		t.Fatalf("same key %q across the hour", a)
	}
}
