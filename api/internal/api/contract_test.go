package api

// What has to agree across files that no compiler checks together: the routes
// here, in API Gateway, in CloudFront and in the app; and the settings the
// Lambdas read against the ones Terraform gives them.

import (
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
)

func readFiles(t *testing.T, globs ...string) string {
	t.Helper()
	var out strings.Builder
	for _, g := range globs {
		files, err := filepath.Glob(g)
		if err != nil || len(files) == 0 {
			t.Fatalf("no files match %s (%v)", g, err)
		}
		for _, name := range files {
			if strings.HasSuffix(name, "_test.go") {
				continue
			}
			b, err := os.ReadFile(name)
			must(t, err)
			out.WriteString(strings.ReplaceAll(string(b), "\r\n", "\n"))
		}
	}
	return out.String()
}

// find returns the first group of every match, sorted, once each.
func find(src, re string) []string {
	set := map[string]bool{}
	for _, m := range regexp.MustCompile(re).FindAllStringSubmatch(src, -1) {
		set[m[1]] = true
	}
	return slices.Sorted(maps.Keys(set))
}

const routeRE = `"((?:GET|POST|PUT|DELETE) /[^"\s]*)"`

func gatewayRoutes(t *testing.T) []string {
	routes := find(readInfra(t), routeRE)
	if len(routes) < 20 {
		t.Fatalf("found only %d routes in infra/main", len(routes))
	}
	return routes
}

func TestRoutesMatchAPIGateway(t *testing.T) {
	same(t, "routes handled here and in infra/main/api.tf", find(readFiles(t, "*.go"), routeRE), gatewayRoutes(t))
}

func TestTheAppOnlyCallsRoutesThatExist(t *testing.T) {
	src := readFiles(t, "../../../web/src/api.ts")
	src = strings.NewReplacer("${door}", "/doors/{}", "${apiRoot}", "").Replace(src)
	calls := find(src, "call<.*?>\\((\"[A-Z]+\", `[^`]+`)")
	if len(calls) < 20 {
		t.Fatalf("found only %d calls in web/src/api.ts", len(calls))
	}
	params := regexp.MustCompile(`\$?\{[^}]*\}`)
	var routes []string
	for _, r := range gatewayRoutes(t) {
		routes = append(routes, params.ReplaceAllString(r, "{}"))
	}
	for _, c := range calls {
		c = strings.NewReplacer(`", `+"`", " ", `"`, "", "`", "").Replace(c)
		if !slices.Contains(routes, params.ReplaceAllString(c, "{}")) {
			t.Errorf("the app calls %s, which has no route", c)
		}
	}
}

// CloudFront sends a path it doesn't know to the website's bucket, which
// answers 403: the app would think it isn't allowed.
func TestCloudFrontPassesEveryRouteToTheAPI(t *testing.T) {
	m := regexp.MustCompile(`(?s)dynamic "ordered_cache_behavior".*?for_each\s*=\s*(?:toset\()?\[(.*?)\]`).FindStringSubmatch(readFiles(t, "../../../infra/main/web.tf"))
	if m == nil {
		t.Fatal("no ordered_cache_behavior list in web.tf")
	}
	patterns := find(m[1], `"([^"]+)"`)
	for _, r := range gatewayRoutes(t) {
		_, path, _ := strings.Cut(r, " ")
		if path == "/google/fulfillment" { // Google calls the API's own address
			continue
		}
		if !slices.ContainsFunc(patterns, func(p string) bool {
			return p == path || strings.HasSuffix(p, "*") && strings.HasPrefix(path, strings.TrimSuffix(p, "*"))
		}) {
			t.Errorf("%s: none of %v matches", r, patterns)
		}
	}
}

// A Lambda that misses a setting exits at start: every request fails.
func TestLambdasGetTheSettingsTheyRead(t *testing.T) {
	src := readInfra(t)
	for name, label := range map[string]string{"lambda": "api", "alerts": "alerts"} {
		read := find(readFiles(t, "../../cmd/"+name+"/*.go"), `(?:mustEnv\(log, |os\.Getenv\()"(\w+)"`)
		body := tfBlocks(src, `resource "aws_lambda_function" "(\w+)"`)[label]
		given := find(body, `(?m)^\s+([A-Z][A-Z_]+)\s*=`)
		if len(read) < 10 {
			t.Fatalf("found only %v in cmd/%s", read, name)
		}
		same(t, "settings cmd/"+name+" reads and Terraform sets", read, given)
	}
}
