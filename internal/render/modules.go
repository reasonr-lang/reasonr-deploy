package render

import (
	"fmt"
	"os"
	"path/filepath"

	"gopkg.in/yaml.v3"
)

// Module is a module of the model's project (reasonr.yaml's requires): its
// path and its directory in the module cache, where reasonr mod download
// put it.
type Module struct {
	Path string `yaml:"path"`
	Dir  string `yaml:"dir"`
}

// Modules are the modules of the project whose sources are model (its
// reasonr.yaml one directory up), from the module cache: REASONR_MODCACHE
// or <user cache>/reasonr/mod, as the compiler keeps it. The engine reads
// them from REASONR_MODULES (path=dir;…).
func Modules(model string) ([]Module, error) {
	if model == "" {
		return nil, nil
	}
	data, err := os.ReadFile(filepath.Join(filepath.Dir(model), "reasonr.yaml"))
	if os.IsNotExist(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var p struct {
		Requires map[string]string `yaml:"requires"`
		Replace  map[string]string `yaml:"replace"`
	}
	if err := yaml.Unmarshal(data, &p); err != nil {
		return nil, fmt.Errorf("reasonr.yaml: %v", err)
	}
	cache := os.Getenv("REASONR_MODCACHE")
	if cache == "" {
		d, err := os.UserCacheDir()
		if err != nil {
			return nil, err
		}
		cache = filepath.Join(d, "reasonr", "mod")
	}
	var mods []Module
	for _, path := range sortedStrings(p.Requires) {
		dir := filepath.Join(cache, filepath.FromSlash(path)+"@"+p.Requires[path])
		if r := p.Replace[path]; filepath.IsAbs(r) {
			dir = r
		} else if r != "" {
			dir = filepath.Join(filepath.Dir(model), r)
		}
		if _, err := os.Stat(dir); err != nil {
			return nil, fmt.Errorf("the module %s@%s is not in the module cache (%s): reasonr mod download in the model", path, p.Requires[path], dir)
		}
		mods = append(mods, Module{Path: path, Dir: dir})
	}
	return mods, nil
}

func sortedStrings(m map[string]string) []string {
	var keys []string
	for k := range m {
		keys = append(keys, k)
	}
	for i := 1; i < len(keys); i++ {
		for j := i; j > 0 && keys[j] < keys[j-1]; j-- {
			keys[j], keys[j-1] = keys[j-1], keys[j]
		}
	}
	return keys
}
