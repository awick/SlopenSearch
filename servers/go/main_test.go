package main

import "testing"

func TestParseConfigDefaults(t *testing.T) {
	t.Setenv("HOST", "")
	t.Setenv("PORT", "")
	t.Setenv("SLOP_DATA_DIR", "")
	t.Setenv("SLOP_IN_MEMORY", "")
	t.Setenv("SLOP_PPROF_ADDR", "")
	t.Setenv("SLOP_MEMORY_LIMIT", "")

	cfg := parseConfig(nil)
	if cfg.host != "127.0.0.1" || cfg.port != "9200" || cfg.dataDir != "data" || cfg.inMemory || cfg.pprofAddr != "" || cfg.memoryLimit != "" {
		t.Fatalf("unexpected defaults: %+v", cfg)
	}
}

func TestParseConfigCLIFlags(t *testing.T) {
	t.Setenv("HOST", "0.0.0.0")
	t.Setenv("PORT", "9291")
	t.Setenv("SLOP_DATA_DIR", "/env/data")
	t.Setenv("SLOP_IN_MEMORY", "")

	cfg := parseConfig([]string{"--host", "127.0.0.2", "--port=9300", "-Epath.data=/cli/data", "--pprof-addr=127.0.0.1:6060", "--memory-limit=4g"})
	if cfg.host != "127.0.0.2" || cfg.port != "9300" || cfg.dataDir != "/cli/data" || cfg.inMemory || cfg.pprofAddr != "127.0.0.1:6060" || cfg.memoryLimit != "4g" {
		t.Fatalf("unexpected cli config: %+v", cfg)
	}

	memCfg := parseConfig([]string{"--data-dir", "/cli/data", "--in-memory"})
	if !memCfg.inMemory || memCfg.dataDir != "" {
		t.Fatalf("expected --in-memory to clear dataDir: %+v", memCfg)
	}
}
