package sim

import (
	"os"
	"testing"

	"gopkg.in/yaml.v3"

	"github.com/sentania/vcenter-api-simulator/internal/serve"
)

// The listener's allowlist and the chart's ingress agree: every default
// ingress path, and every service path the chart test requires it to route,
// is served (not 404 at the guard), so a path added to one is added to the
// other.
func TestChartIngressPathsAreServed(t *testing.T) {
	text, err := os.ReadFile("../../charts/vcenter-api-simulator/values.yaml")
	if err != nil {
		t.Fatal(err)
	}
	var chart struct {
		Ingress struct {
			Paths []string `yaml:"paths"`
		} `yaml:"ingress"`
	}
	if err := yaml.Unmarshal(text, &chart); err != nil {
		t.Fatal(err)
	}
	if len(chart.Ingress.Paths) == 0 {
		t.Fatal("the chart has no default ingress paths")
	}
	paths := append([]string{}, chart.Ingress.Paths...)
	paths = append(paths,
		"/sdk/vsanServiceVersions.xml", "/vsanHealth/vsanServiceVersions.xml",
		lookupPath, ssoAdminPath, stsPath, licensePath, licenseCookiePath,
		"/api/session", legacySessionPath, caRootPath, caRootAPIPath, saltPath,
		pbmPath, smsPath, smsCookiePath)
	for _, p := range paths {
		if !serve.APIPath(p) {
			t.Errorf("%s is routed by the chart's ingress but answered 404 by the listener", p)
		}
	}
}
