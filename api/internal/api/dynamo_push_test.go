package api

import (
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb/types"
)

// Same rule as TestStatusUpdatesUseExactlyTheirPlaceholders: every value an
// expression is given must be used, and every one it uses must be given.
func checkPlaceholders(t *testing.T, name, expr string, values map[string]types.AttributeValue) {
	t.Helper()
	for k := range values {
		if !strings.Contains(expr, k) {
			t.Errorf("%s: value %s is never used in %q", name, k, expr)
		}
	}
	for _, word := range strings.FieldsFunc(expr, func(r rune) bool { return r == ' ' || r == ',' || r == '(' || r == ')' }) {
		if strings.HasPrefix(word, ":") && values[word] == nil {
			t.Errorf("%s: %s is used but has no value", name, word)
		}
	}
}

func TestSettingsUpdateUsesExactlyItsPlaceholders(t *testing.T) {
	a, r := 60, 0
	for name, c := range map[string]SettingsChange{
		"alert only":    {OpenAlertMin: &a},
		"reminder only": {OpenReminderMin: &r},
		"both":          {OpenAlertMin: &a, OpenReminderMin: &r},
	} {
		in := settingsUpdate("settings", "1", c, "Safwan", t0)
		checkPlaceholders(t, name, aws.ToString(in.UpdateExpression), in.ExpressionAttributeValues)
		if in.ReturnValues != types.ReturnValueAllOld {
			t.Errorf("%s: the audit needs the old values", name)
		}
	}
}

func TestAlertClaimIsACompareAndSwap(t *testing.T) {
	next := AlertState{Exists: true, StateSinceMS: 2, SentAtMS: 3, Count: 1}
	first := alertClaim("settings", "1", AlertState{}, next)
	if aws.ToString(first.ConditionExpression) != "attribute_not_exists(k)" || first.ExpressionAttributeValues != nil {
		t.Fatalf("first claim: %q %v", aws.ToString(first.ConditionExpression), first.ExpressionAttributeValues)
	}
	again := alertClaim("settings", "1", next, AlertState{Exists: true, StateSinceMS: 2, SentAtMS: 9, Count: 2})
	checkPlaceholders(t, "reminder claim", aws.ToString(again.ConditionExpression), again.ExpressionAttributeValues)
	if !strings.Contains(aws.ToString(again.ConditionExpression), "sent_at_ms") {
		t.Fatal("a reminder claim must check the last send time")
	}
}

func TestSettingsFromFillsDefaults(t *testing.T) {
	if got := settingsFrom(nil); got != DefaultSettings {
		t.Fatalf("empty item: %+v", got)
	}
	got := settingsFrom(map[string]types.AttributeValue{"open_reminder_min": n(0), "updated_by": s("Safwan")})
	if got.OpenAlertMin != 90 || got.OpenReminderMin != 0 || got.UpdatedBy != "Safwan" {
		t.Fatalf("partial item: %+v", got)
	}
}
