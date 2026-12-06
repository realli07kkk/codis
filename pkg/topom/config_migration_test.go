// Copyright 2016 CodisLabs. All Rights Reserved.
// Licensed under the MIT (MIT-LICENSE.txt) license.

package topom

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestMigrationAsyncBatchDefaults pins the tuned default semi-async migration
// batch size (D3): 500 bulks and 2000 keys per batch.
func TestMigrationAsyncBatchDefaults(t *testing.T) {
	c := NewDefaultConfig()
	if c.MigrationAsyncMaxBulks != 500 {
		t.Fatalf("migration_async_maxbulks = %d, want 500", c.MigrationAsyncMaxBulks)
	}
	if c.MigrationAsyncNumKeys != 2000 {
		t.Fatalf("migration_async_numkeys = %d, want 2000", c.MigrationAsyncNumKeys)
	}
	if !strings.Contains(DefaultConfig, "migration_async_maxbulks = 500") {
		t.Fatal("DefaultConfig does not advertise migration_async_maxbulks = 500")
	}
	if !strings.Contains(DefaultConfig, "migration_async_numkeys = 2000") {
		t.Fatal("DefaultConfig does not advertise migration_async_numkeys = 2000")
	}
}

// TestMigrationAsyncBatchOverrides keeps both keys overridable: an existing
// config file with the historical 200/500 values still loads unchanged, and a
// config file that omits the keys falls back to the new defaults.
func TestMigrationAsyncBatchOverrides(t *testing.T) {
	write := func(t *testing.T, body string) *Config {
		t.Helper()
		path := filepath.Join(t.TempDir(), "dashboard.toml")
		if err := os.WriteFile(path, []byte(body), 0600); err != nil {
			t.Fatalf("write dashboard config: %v", err)
		}
		c := NewDefaultConfig()
		if err := c.LoadFromFile(path); err != nil {
			t.Fatalf("load dashboard config: %v", err)
		}
		return c
	}

	t.Run("historical values still load", func(t *testing.T) {
		body := strings.Replace(DefaultConfig, "migration_async_maxbulks = 500", "migration_async_maxbulks = 200", 1)
		body = strings.Replace(body, "migration_async_numkeys = 2000", "migration_async_numkeys = 500", 1)
		c := write(t, body)
		if c.MigrationAsyncMaxBulks != 200 || c.MigrationAsyncNumKeys != 500 {
			t.Fatalf("overridden batch parameters = %d/%d, want 200/500",
				c.MigrationAsyncMaxBulks, c.MigrationAsyncNumKeys)
		}
	})

	t.Run("custom values still load", func(t *testing.T) {
		body := strings.Replace(DefaultConfig, "migration_async_maxbulks = 500", "migration_async_maxbulks = 64", 1)
		body = strings.Replace(body, "migration_async_numkeys = 2000", "migration_async_numkeys = 128", 1)
		c := write(t, body)
		if c.MigrationAsyncMaxBulks != 64 || c.MigrationAsyncNumKeys != 128 {
			t.Fatalf("overridden batch parameters = %d/%d, want 64/128",
				c.MigrationAsyncMaxBulks, c.MigrationAsyncNumKeys)
		}
	})

	t.Run("omitted keys keep the new defaults", func(t *testing.T) {
		body := strings.Replace(DefaultConfig, "migration_async_maxbulks = 500\n", "", 1)
		body = strings.Replace(body, "migration_async_numkeys = 2000\n", "", 1)
		if strings.Contains(body, "migration_async_maxbulks") || strings.Contains(body, "migration_async_numkeys") {
			t.Fatal("the test config still defines the migration batch keys")
		}
		c := write(t, body)
		if c.MigrationAsyncMaxBulks != 500 || c.MigrationAsyncNumKeys != 2000 {
			t.Fatalf("defaults after loading a config without the keys = %d/%d, want 500/2000",
				c.MigrationAsyncMaxBulks, c.MigrationAsyncNumKeys)
		}
	})
}

// TestShippedDashboardConfigLoads keeps the generated config file loadable and
// in sync with the tuned defaults.
func TestShippedDashboardConfigLoads(t *testing.T) {
	c := NewDefaultConfig()
	if err := c.LoadFromFile(filepath.Join("..", "..", "config", "dashboard.toml")); err != nil {
		t.Fatalf("load shipped dashboard.toml: %v", err)
	}
	if c.MigrationAsyncMaxBulks != 500 {
		t.Fatalf("shipped migration_async_maxbulks = %d, want 500", c.MigrationAsyncMaxBulks)
	}
	if c.MigrationAsyncNumKeys != 2000 {
		t.Fatalf("shipped migration_async_numkeys = %d, want 2000", c.MigrationAsyncNumKeys)
	}
}
