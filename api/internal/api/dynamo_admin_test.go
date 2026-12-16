package api

import (
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
)

// DynamoDB rejects an update whose ExpressionAttributeValues or Names hold
// anything the expressions don't use ("allow" once failed exactly so), and
// one that uses a placeholder it wasn't given. Check every status's update.
func TestStatusUpdatesUseExactlyTheirPlaceholders(t *testing.T) {
	check := func(name string, in *dynamodb.UpdateItemInput) {
		t.Helper()
		expr := aws.ToString(in.UpdateExpression) + " " + aws.ToString(in.ConditionExpression)
		for k := range in.ExpressionAttributeValues {
			if !strings.Contains(expr, k) {
				t.Errorf("%s: value %s is never used in %q", name, k, expr)
			}
		}
		for k := range in.ExpressionAttributeNames {
			if !strings.Contains(expr, k) {
				t.Errorf("%s: name %s is never used in %q", name, k, expr)
			}
		}
		for _, word := range strings.FieldsFunc(expr, func(r rune) bool { return r == ' ' || r == ',' || r == '(' || r == ')' }) {
			if strings.HasPrefix(word, ":") && in.ExpressionAttributeValues[word] == nil {
				t.Errorf("%s: %s is used but has no value", name, word)
			}
		}
	}
	for _, st := range []string{StatusActive, StatusRestricted, StatusRevoked} {
		check("key "+st, tokenStatusUpdate("tokens", "h", st, t0))
	}
	for _, st := range []string{StatusActive, StatusRestricted, StatusRemoved} {
		check("person "+st, personStatusUpdate("people", "sub", st, t0))
	}
}
