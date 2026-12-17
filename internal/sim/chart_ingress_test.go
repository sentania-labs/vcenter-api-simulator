package sim

import (
	"os"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

// Every service path the simulator answers is under one of the chart's
// default ingress paths, so a service added here cannot be left unrouted
// there (#92). The ingress matches by path element (pathType Prefix).
func TestChartIngressCoversEveryServicePath(t *testing.T) {
	const values = "../../charts/vcenter-api-simulator/values.yaml"
	text, err := os.ReadFile(values)
	if err != nil {
		t.Fatal(err)
	}
	var chart struct {
		Ingress struct {
			Paths    []string `yaml:"paths"`
			PathType string   `yaml:"pathType"`
		} `yaml:"ingress"`
	}
	if err := yaml.Unmarshal(text, &chart); err != nil {
		t.Fatal(err)
	}
	if chart.Ingress.PathType != "Prefix" || len(chart.Ingress.Paths) == 0 {
		t.Fatalf("%s: ingress paths %v of type %q, want Prefix paths", values, chart.Ingress.Paths, chart.Ingress.PathType)
	}
	for _, served := range []string{
		"/sdk", "/sdk/vsanServiceVersions.xml", "/vsanHealth", "/vsanHealth/vsanServiceVersions.xml",
		lookupPath, ssoAdminPath, stsPath, licensePath, licenseCookiePath,
		"/api", "/api/session", legacySessionPath, caRootPath, caRootAPIPath, saltPath, "/stats", "/wcp",
		pbmPath, smsPath, smsCookiePath,
	} {
		routed := false
		for _, prefix := range chart.Ingress.Paths {
			if served == prefix || strings.HasPrefix(served, strings.TrimSuffix(prefix, "/")+"/") {
				routed = true
				break
			}
		}
		if !routed {
			t.Errorf("%s: no default ingress path routes %s (paths %v)", values, served, chart.Ingress.Paths)
		}
	}
}
