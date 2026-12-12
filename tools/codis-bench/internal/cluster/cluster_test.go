package cluster

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestLoadClusterAndTOMLRewrite(t *testing.T) {
	dir := t.TempDir()
	clusterFile := filepath.Join(dir, "cluster.json")
	content := `{
  "status": "ready",
  "product": "codis-demo",
  "bin_dir": "/tmp/codis/bin",
  "dashboard": {"addr": "0.0.0.0:18080", "port": 18080},
  "groups": [
    {"gid": 1, "servers": [{"addr": "127.0.0.1:6379", "role": "master"}, {"addr": "127.0.0.1:6380", "role": "replica"}]},
    {"gid": 2, "servers": [{"addr": "127.0.0.1:6381", "role": "master"}]}
  ],
  "proxies": [
    {"index": 0, "addr": "0.0.0.0:19000", "admin_addr": "0.0.0.0:11080", "pid": 12345}
  ]
}`
	if err := os.WriteFile(clusterFile, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	spec, err := Load(clusterFile)
	if err != nil {
		t.Fatal(err)
	}
	if spec.XAuth != XAuthFor("codis-demo") || len(spec.XAuth) != 32 {
		t.Fatalf("unexpected xauth: %q", spec.XAuth)
	}
	masters := spec.GroupMasters()
	if len(masters) != 2 || masters[0].Addr != "127.0.0.1:6379" || masters[1].Addr != "127.0.0.1:6381" {
		t.Fatalf("unexpected masters: %+v", masters)
	}
	if got := spec.Proxies[0].ConnectAddr(); got != "127.0.0.1:19000" {
		t.Fatalf("ConnectAddr=%q want 127.0.0.1:19000", got)
	}

	tomlPath := filepath.Join(dir, "proxy.toml")
	if err := os.WriteFile(tomlPath, []byte("hot_key_cache_enabled = false\nproduct_name = \"codis-demo\"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := RewriteTOML(tomlPath, map[string]any{
		"hot_key_cache_enabled": true,
		"hot_key_cache_keys":    []string{"k1", "k2"},
	}); err != nil {
		t.Fatal(err)
	}
	raw, _ := os.ReadFile(tomlPath)
	txt := string(raw)
	if !strings.Contains(txt, "hot_key_cache_enabled = true") || !strings.Contains(txt, `hot_key_cache_keys = ["k1", "k2"]`) {
		t.Fatalf("unexpected rewritten TOML:\n%s", txt)
	}
}

func TestMirrorTargetRejectsStaleBinary(t *testing.T) {
	dir := t.TempDir()
	script := "#!/bin/sh\nif [ \"$1\" = --version ]; then echo 'Other server v=9.2.1'; fi\n"
	if err := os.WriteFile(filepath.Join(dir, "codis-server"), []byte(script), 0700); err != nil {
		t.Fatal(err)
	}
	if _, err := StartMirrorTarget(dir, dir); err == nil || !strings.Contains(err.Error(), "Valkey 9.2.1") {
		t.Fatalf("旧引擎未被预检拒绝: %v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, "mirror-target")); !os.IsNotExist(err) {
		t.Fatalf("预检失败不应创建压测目标目录")
	}
}
