// Package needs works out the dependencies a platform needs from what it
// already says: the engine's configuration (the stores, the bus, the KMS,
// the files, the sign-in) and the manifest's plugins. An environment
// deploys exactly these (plan 0042 §3.1).
package needs

import (
	"fmt"
	"os"
	"sort"
	"strings"

	"gopkg.in/yaml.v3"
)

// Need is a dependency and why the platform needs it.
type Need struct {
	Name string
	Why  []string
}

// Set is the needs by name.
type Set map[string]*Need

func (s Set) add(name, why string) {
	n := s[name]
	if n == nil {
		n = &Need{Name: name}
		s[name] = n
	}
	n.Why = append(n.Why, why)
}

// Names are the needs' names, sorted.
func (s Set) Names() []string {
	var names []string
	for n := range s {
		names = append(names, n)
	}
	sort.Strings(names)
	return names
}

// storeTypes maps a store's type to the dependency serving it.
var storeTypes = map[string]string{
	"postgres":   "postgres",
	"mongodb":    "mongodb",
	"clickhouse": "clickhouse", // the analytics store (compiler plan 0047)
}

// Config reads the needs of an engine's configuration.
func Config(file string) (Set, error) {
	data, err := os.ReadFile(file)
	if err != nil {
		return nil, err
	}
	var c struct {
		Stores        map[string]struct{ Type string } `yaml:"stores"`
		Bus           *struct{ Type string }           `yaml:"bus"`
		Files         any                              `yaml:"files"`
		Notifications *struct {
			Hub *struct{ Type string } `yaml:"hub"`
		} `yaml:"notifications"`
		Crypto *struct {
			KMS *struct{ Type string } `yaml:"kms"`
		} `yaml:"crypto"`
		Auth []struct {
			Type   string `yaml:"type"`
			Issuer string `yaml:"issuer"`
		} `yaml:"auth"`
		Telemetry *struct {
			Metrics *struct{ Type string } `yaml:"metrics"`
			Traces  *struct{ Type string } `yaml:"traces"`
		} `yaml:"telemetry"`
		Egress *struct {
			Recognizer *struct{ Type string } `yaml:"recognizer"`
		} `yaml:"egress"`
	}
	if err := yaml.Unmarshal(data, &c); err != nil {
		return nil, fmt.Errorf("%s: %v", file, err)
	}
	s := Set{}
	var stores []string
	for name := range c.Stores {
		stores = append(stores, name)
	}
	sort.Strings(stores)
	for _, name := range stores {
		if dep := storeTypes[c.Stores[name].Type]; dep != "" {
			s.add(dep, "the store "+name)
		}
	}
	if c.Bus != nil && c.Bus.Type == "kafka" {
		s.add("kafka", "the bus")
	}
	if c.Notifications != nil && c.Notifications.Hub != nil {
		if dep := storeTypes[c.Notifications.Hub.Type]; dep != "" {
			s.add(dep, "the notifications' hub")
		}
	}
	if c.Crypto != nil && c.Crypto.KMS != nil && c.Crypto.KMS.Type == "vault" {
		s.add("vault", "the KMS")
	}
	if f, ok := c.Files.(map[string]any); ok && f["type"] == "s3" {
		s.add("s3", "the files")
	}
	for _, a := range c.Auth {
		if a.Type == "oidc" && strings.Contains(a.Issuer, "/realms/") {
			s.add("keycloak", "the sign-in (a Keycloak realm per tenant)")
		}
	}
	// Presidio's analyzer finds personal data in the free text that goes
	// to external models (compiler plan 0054), inside the perimeter.
	if c.Egress != nil && c.Egress.Recognizer != nil && c.Egress.Recognizer.Type == "presidio" {
		s.add("presidio", "the egress guard's recognizer")
	}
	// The monitoring stack watches an engine that serves its metrics or
	// exports its traces (compiler plan 0048, §7).
	if t := c.Telemetry; t != nil {
		if t.Metrics != nil && t.Metrics.Type == "prometheus" {
			s.add("monitoring", "the metrics")
		}
		if t.Traces != nil && t.Traces.Type == "otlp" {
			s.add("monitoring", "the traces")
		}
	}
	return s, nil
}

// ClickHouseStores are the engine's stores on ClickHouse by name, each
// with its cluster: a cluster of copies names it.
func ClickHouseStores(file string) (map[string]string, error) {
	data, err := os.ReadFile(file)
	if err != nil {
		return nil, err
	}
	var c struct {
		Stores map[string]struct {
			Type    string `yaml:"type"`
			Cluster string `yaml:"cluster"`
		} `yaml:"stores"`
	}
	if err := yaml.Unmarshal(data, &c); err != nil {
		return nil, fmt.Errorf("%s: %v", file, err)
	}
	out := map[string]string{}
	for name, s := range c.Stores {
		if s.Type == "clickhouse" {
			out[name] = s.Cluster
		}
	}
	return out, nil
}

// pluginDeps maps an adapter module to the dependency it talks to.
var pluginDeps = map[string]string{
	"reasonr-postgres":   "postgres",
	"reasonr-mongodb":    "mongodb",
	"reasonr-kafka":      "kafka",
	"reasonr-vault":      "vault",
	"reasonr-clickhouse": "clickhouse",
}

// Manifest reads the adapters a platform's manifest links: a dependency
// whose adapter is not linked cannot be used, whatever the configuration
// says.
func Manifest(file string) (map[string]bool, error) {
	data, err := os.ReadFile(file)
	if err != nil {
		return nil, err
	}
	var m struct {
		Plugins []string `yaml:"plugins"`
	}
	if err := yaml.Unmarshal(data, &m); err != nil {
		return nil, fmt.Errorf("%s: %v", file, err)
	}
	linked := map[string]bool{}
	for _, p := range m.Plugins {
		path := strings.Fields(p)[0]
		for adapter, dep := range pluginDeps {
			if strings.Contains(path, "/"+adapter+"/") || strings.HasSuffix(path, "/"+adapter) {
				linked[dep] = true
			}
		}
	}
	return linked, nil
}

// Adapted reports whether a dependency is reached through an adapter the
// manifest must link (the others are the engine's own: S3, Keycloak).
func Adapted(dep string) bool {
	for _, d := range pluginDeps {
		if d == dep {
			return true
		}
	}
	return false
}

// EnvVars are the variables an engine's configuration reads: every value
// of a key ending in _env.
func EnvVars(file string) ([]string, error) {
	data, err := os.ReadFile(file)
	if err != nil {
		return nil, err
	}
	var doc any
	if err := yaml.Unmarshal(data, &doc); err != nil {
		return nil, fmt.Errorf("%s: %v", file, err)
	}
	seen := map[string]bool{}
	var walk func(v any)
	walk = func(v any) {
		switch t := v.(type) {
		case map[string]any:
			for k, x := range t {
				if s, ok := x.(string); ok && strings.HasSuffix(k, "_env") {
					seen[s] = true
				}
				walk(x)
			}
		case []any:
			for _, x := range t {
				walk(x)
			}
		}
	}
	walk(doc)
	var vars []string
	for v := range seen {
		vars = append(vars, v)
	}
	sort.Strings(vars)
	return vars, nil
}
