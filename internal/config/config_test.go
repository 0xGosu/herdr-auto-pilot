package config

import (
	"bytes"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"strings"
	"testing"
	"time"
)

// loadWithLogs loads a config and returns what it warned about. The
// once-per-process latch is cleared first: it exists to stop a warning
// repeating for the operator, not to hide it from the next test.
func loadWithLogs(path string) (Config, string, error) {
	resetWarnOnceForTest()
	var logs bytes.Buffer
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
	defer slog.SetDefault(previous)
	cfg, err := Load(path)
	return cfg, logs.String(), err
}

func TestDeprecationWarningIsNotRepeatedPerLoad(t *testing.T) {
	// Load runs on every daemon reload nudge, TUI refresh and CLI invocation.
	// Re-warning each time is what turned three deprecated keys into 1842 log
	// lines in one tail window of a live 1.9 GB log.
	path := filepath.Join(t.TempDir(), "config.toml")
	if err := os.WriteFile(path, []byte("[limits]\nescalation_dedup_window_seconds = 300\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	_, first, err := loadWithLogs(path)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(first, "escalation_dedup_window_seconds") {
		t.Fatalf("the operator must be told once, got %q", first)
	}

	// Same process, second load: silent.
	var logs bytes.Buffer
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
	defer slog.SetDefault(previous)
	if _, err := Load(path); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(logs.String(), "escalation_dedup_window_seconds") {
		t.Errorf("the warning repeated on reload, got %q", logs.String())
	}
}

func TestLoadMissingFileYieldsDefaults(t *testing.T) {
	cfg, err := Load(filepath.Join(t.TempDir(), "nope.toml"))
	if err != nil {
		t.Fatalf("missing file must not error: %v", err)
	}
	d := Default()
	if cfg.ConfidenceThresholds != d.ConfidenceThresholds || cfg.Learning != d.Learning || cfg.Limits != d.Limits {
		t.Errorf("expected pure defaults, got %+v", cfg)
	}
	want := ConfidenceThresholds{
		Minimum: 0.50, Idle: 0.65, Approval: 0.70,
		Choice: 0.70, Error: 0.75,
	}
	if cfg.ConfidenceThresholds != want {
		t.Errorf("confidence threshold defaults = %+v, want %+v", cfg.ConfidenceThresholds, want)
	}
}

func TestLoadPartialConfigFillsDefaults(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.toml")
	os.WriteFile(path, []byte("[confidence_thresholds]\napproval = 0.95\n"), 0o600)
	cfg, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.ConfidenceThresholds.Approval != 0.95 {
		t.Errorf("explicit value lost: %v", cfg.ConfidenceThresholds.Approval)
	}
	if cfg.ConfidenceThresholds.Idle != Default().ConfidenceThresholds.Idle {
		t.Errorf("missing values should fall back to defaults, got %v", cfg.ConfidenceThresholds.Idle)
	}
	if cfg.Learning.GraduationN != Default().Learning.GraduationN {
		t.Errorf("graduation N default lost: %d", cfg.Learning.GraduationN)
	}
	if cfg.Learning.ConfirmationWeight != Default().Learning.ConfirmationWeight {
		t.Errorf("confirmation_weight default lost: %v", cfg.Learning.ConfirmationWeight)
	}
	// PaneSalientChars is unset here: 0 is the valid "use the built-in
	// default" sentinel (the domain layer applies DefaultPaneSalientChars),
	// so fillZeroes must leave it at 0 rather than freezing a value.
	if cfg.Embedding.PaneSalientChars != 0 {
		t.Errorf("unset pane_salient_chars should stay 0 (use-default), got %d", cfg.Embedding.PaneSalientChars)
	}
}

func TestRetiredEscalationDedupKeysIgnoredWarnedAndDroppedOnSave(t *testing.T) {
	// The escalation duplicate-ask tuning was made a hard constant (it moved to
	// the daemon package). An existing config that still carries the retired keys
	// must load cleanly (silently ignored, not rejected — so an upgrade never
	// breaks a running deployment), warn the operator that they no longer apply,
	// and drop them on the next Save.
	path := filepath.Join(t.TempDir(), "config.toml")
	if err := os.WriteFile(path, []byte("[limits]\nmax_error_retries = 4\nescalation_dedup_window_seconds = 120\nescalation_dedup_jitter_percent = 0\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, logs, err := loadWithLogs(path)
	if err != nil {
		t.Fatalf("a config with the retired dedup keys must still load, got error: %v", err)
	}
	if !strings.Contains(logs, "escalation_dedup_window_seconds") ||
		!strings.Contains(logs, "escalation_dedup_jitter_percent") ||
		!strings.Contains(logs, "no longer supported") {
		t.Errorf("retired dedup-key warnings missing or unclear: %q", logs)
	}
	// The still-live sibling in the same table is honored, proving the table
	// parsed rather than being skipped wholesale.
	if cfg.Limits.MaxErrorRetries != 4 {
		t.Errorf("max_error_retries alongside the retired keys was lost: %d", cfg.Limits.MaxErrorRetries)
	}
	if err := Save(path, cfg); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(data), "escalation_dedup_window_seconds") ||
		strings.Contains(string(data), "escalation_dedup_jitter_percent") {
		t.Fatalf("saved config must drop the removed dedup keys:\n%s", data)
	}
}

func TestRetiredEmbeddingMaxFailuresKeyIgnoredWarnedAndDroppedOnSave(t *testing.T) {
	// embedding.max_consecutive_failures was made a fixed internal constant. An
	// existing config carrying it must still load, warn, and lose the key on Save.
	path := filepath.Join(t.TempDir(), "config.toml")
	if err := os.WriteFile(path, []byte("[embedding]\nmax_consecutive_failures = 10\nsimilarity_threshold = 0.8\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, logs, err := loadWithLogs(path)
	if err != nil {
		t.Fatalf("a config with the retired embedding key must still load, got error: %v", err)
	}
	if !strings.Contains(logs, "max_consecutive_failures") || !strings.Contains(logs, "no longer supported") {
		t.Errorf("retired embedding-key warning missing or unclear: %q", logs)
	}
	if cfg.Embedding.SimilarityThreshold != 0.8 {
		t.Errorf("sibling embedding setting lost: %v", cfg.Embedding.SimilarityThreshold)
	}
	if err := Save(path, cfg); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(data), "max_consecutive_failures") {
		t.Fatalf("saved config must drop the removed embedding key:\n%s", data)
	}
}

func TestDeprecatedVerifyUnblockMsIgnoredAndDroppedOnSave(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.toml")
	os.WriteFile(path, []byte("[limits]\nverify_unblock_ms = 0\nmax_error_retries = 4\n"), 0o600)
	cfg, logs, err := loadWithLogs(path)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(logs, "no longer supported") || !strings.Contains(logs, "always waits 1000ms") {
		t.Errorf("legacy verify_unblock_ms warning missing or unclear: %q", logs)
	}
	if cfg.Limits.MaxErrorRetries != 4 {
		t.Errorf("sibling limit lost: %d", cfg.Limits.MaxErrorRetries)
	}
	if err := Save(path, cfg); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(data), "verify_unblock_ms") {
		t.Fatalf("saved config must drop removed verify_unblock_ms:\n%s", data)
	}
}

func TestDeprecatedGPULayersIgnoredAndDroppedOnSave(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.toml")
	os.WriteFile(path, []byte("[embedding]\ngpu_layers = 8\nsimilarity_threshold = 0.8\n"), 0o600)
	cfg, logs, err := loadWithLogs(path)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(logs, "no longer supported") || !strings.Contains(logs, "CPU") {
		t.Errorf("legacy gpu_layers warning missing or unclear: %q", logs)
	}
	if cfg.Embedding.SimilarityThreshold != 0.8 {
		t.Errorf("sibling embedding value lost: %v", cfg.Embedding.SimilarityThreshold)
	}
	if err := Save(path, cfg); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(data), "gpu_layers") {
		t.Fatalf("saved config must drop removed gpu_layers:\n%s", data)
	}
}

func TestDeprecatedInferredTaskBarIgnoredAndDroppedOnSave(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.toml")
	os.WriteFile(path, []byte("[confidence_thresholds]\ninferred_task_bar = 0.9\nidle = 0.6\n"), 0o600)
	cfg, logs, err := loadWithLogs(path)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(logs, "no longer supported") || !strings.Contains(logs, "minimum") {
		t.Errorf("legacy inferred_task_bar warning missing or unclear: %q", logs)
	}
	if cfg.ConfidenceThresholds.Idle != 0.6 {
		t.Errorf("sibling threshold value lost: %v", cfg.ConfidenceThresholds.Idle)
	}
	if err := Save(path, cfg); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(data), "inferred_task_bar") {
		t.Fatalf("saved config must drop removed inferred_task_bar:\n%s", data)
	}
}

func TestPaneSalientCharsRoundTrip(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.toml")
	os.WriteFile(path, []byte("[embedding]\npane_salient_chars = 1200\n"), 0o600)
	cfg, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Embedding.PaneSalientChars != 1200 {
		t.Errorf("explicit pane_salient_chars lost: %d", cfg.Embedding.PaneSalientChars)
	}
}

func TestConfirmationWeightClampAndOverride(t *testing.T) {
	// A weight < 1 is invalid (would penalize confirmations) → falls back to
	// the default; an explicit 1.0 (boost disabled) and >1 are preserved.
	cases := []struct {
		toml string
		want float64
	}{
		{"[learning]\nconfirmation_weight = 0.0\n", Default().Learning.ConfirmationWeight},
		{"[learning]\nconfirmation_weight = 0.5\n", Default().Learning.ConfirmationWeight},
		{"[learning]\nconfirmation_weight = 1.0\n", 1.0},
		{"[learning]\nconfirmation_weight = 6.0\n", 6.0},
		// Non-finite values (TOML accepts inf/nan) must fall back — a NaN/Inf
		// weight would produce a NaN score that bypasses the confidence gate.
		{"[learning]\nconfirmation_weight = inf\n", Default().Learning.ConfirmationWeight},
		{"[learning]\nconfirmation_weight = +inf\n", Default().Learning.ConfirmationWeight},
		{"[learning]\nconfirmation_weight = nan\n", Default().Learning.ConfirmationWeight},
	}
	for _, c := range cases {
		path := filepath.Join(t.TempDir(), "config.toml")
		os.WriteFile(path, []byte(c.toml), 0o600)
		cfg, err := Load(path)
		if err != nil {
			t.Fatalf("load %q: %v", c.toml, err)
		}
		if cfg.Learning.ConfirmationWeight != c.want {
			t.Errorf("%q → confirmation_weight %.2f, want %.2f", c.toml, cfg.Learning.ConfirmationWeight, c.want)
		}
	}
}

func TestLoadMalformedTOMLRejectedSafely(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.toml")
	os.WriteFile(path, []byte("thresholds = [[[broken"), 0o600)
	cfg, err := Load(path)
	if err == nil {
		t.Fatal("malformed TOML must be rejected with a clear error")
	}
	// Fail-safe: the returned config is still usable defaults.
	if cfg.Learning.GraduationN != Default().Learning.GraduationN {
		t.Error("malformed config should fall back to defaults")
	}
}

func TestPerSituationThresholdsIndependent(t *testing.T) {
	// FR-009: each threshold independently editable; reload applies changes.
	path := filepath.Join(t.TempDir(), "config.toml")
	os.WriteFile(path, []byte("[confidence_thresholds]\napproval = 0.9\nidle = 0.6\n"), 0o600)
	cfg, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.ConfidenceThresholds.Approval <= cfg.ConfidenceThresholds.Idle {
		t.Error("approval should require more confidence than idle per this config")
	}

	// Simulated reload with an edit.
	os.WriteFile(path, []byte("[confidence_thresholds]\napproval = 0.7\nidle = 0.6\n"), 0o600)
	cfg2, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if cfg2.ConfidenceThresholds.Approval != 0.7 {
		t.Errorf("reload should pick up the edit, got %v", cfg2.ConfidenceThresholds.Approval)
	}
}

func TestLegacyThresholdsTableMigratesOnSave(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.toml")
	if err := os.WriteFile(path, []byte("[thresholds]\nminimum = 0.55\napproval = 0.91\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.ConfidenceThresholds.Minimum != 0.55 || cfg.ConfidenceThresholds.Approval != 0.91 {
		t.Fatalf("legacy thresholds not loaded: %+v", cfg.ConfidenceThresholds)
	}
	if err := Save(path, cfg); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	text := string(data)
	if !strings.Contains(text, "[confidence_thresholds]") || strings.Contains(text, "[thresholds]") {
		t.Fatalf("legacy table not migrated on save:\n%s", text)
	}
}

// TestCanonicalThresholdsTableBeatsLegacyTable pins the presence check that
// decides the [thresholds] -> [confidence_thresholds] migration. Load reads
// presence from the RAW file, because once decoded a canonical table written at
// its defaults is indistinguishable from an absent one — and the canonical
// table here carries NONE of the keys the legacy one sets, so only genuine
// table-presence detection (not "did any canonical value change") can pick the
// winner. Getting this backwards silently reinstates thresholds an operator
// migrated away from, which is a safety gate moving on its own.
func TestCanonicalThresholdsTableBeatsLegacyTable(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.toml")
	// Canonical table present but setting only `idle`; legacy sets `minimum`
	// and `approval`. Neither legacy value may survive.
	body := "[confidence_thresholds]\nidle = 0.42\n\n[thresholds]\nminimum = 0.55\napproval = 0.91\n"
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	def := Default()
	if cfg.ConfidenceThresholds.Idle != 0.42 {
		t.Errorf("canonical idle = %v, want 0.42", cfg.ConfidenceThresholds.Idle)
	}
	if cfg.ConfidenceThresholds.Minimum != def.ConfidenceThresholds.Minimum {
		t.Errorf("legacy minimum leaked: got %v, want the default %v",
			cfg.ConfidenceThresholds.Minimum, def.ConfidenceThresholds.Minimum)
	}
	if cfg.ConfidenceThresholds.Approval != def.ConfidenceThresholds.Approval {
		t.Errorf("legacy approval leaked: got %v, want the default %v",
			cfg.ConfidenceThresholds.Approval, def.ConfidenceThresholds.Approval)
	}
}

// TestIllTypedRemovedKeyCannotBreakTheThresholdsMigration pins the reason every
// legacyKeys field is type-free. All the deprecated/removed keys are probed
// from ONE shared decode, and BurntSushi aborts the whole decode on the first
// type mismatch — walking the file's key map, so WHICH fields were populated
// first varies between runs. If those probes carried real types, an ignored key
// an operator happens to have written as the wrong type (`gpu_layers = 0.5` on
// an int field) could abort the pass before the `[thresholds]` table was read,
// silently resetting migrated confidence gates — intermittently, which is the
// worst way for a safety gate to move.
//
// Every removed key here is deliberately the WRONG type for what it names.
func TestIllTypedRemovedKeyCannotBreakTheThresholdsMigration(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.toml")
	body := "" +
		"[thresholds]\nminimum = 0.55\napproval = 0.91\n\n" +
		"[embedding]\ngpu_layers = 0.5\nmax_consecutive_failures = \"lots\"\n\n" +
		"[limits]\nescalation_dedup_jitter_percent = 5.0\nverify_unblock_ms = true\n\n" +
		"[llm]\nrewrite_command = \"claude -p\"\nrewrite_timeout_seconds = 1.5\n"
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	// Repeated because the failure this guards against is nondeterministic: it
	// depends on Go map iteration order inside the decoder, so a single passing
	// run proves nothing.
	for i := 0; i < 50; i++ {
		cfg, err := Load(path)
		if err != nil {
			t.Fatalf("run %d: %v", i, err)
		}
		if cfg.ConfidenceThresholds.Minimum != 0.55 || cfg.ConfidenceThresholds.Approval != 0.91 {
			t.Fatalf("run %d: legacy [thresholds] lost to an ill-typed removed key: %+v",
				i, cfg.ConfidenceThresholds)
		}
	}
}

// TestScalarWrittenUnderATableNameIsIgnoredNotFatal covers the STRUCTURAL
// mismatch the scalar cases above cannot reach. `thresholds = 5` writes a
// scalar where a table belongs; `thresholds` has no Config field, so the main
// decode does not reject it first and it lands in the shared legacy probe. The
// probe field is `*any` (not a map) precisely so this cannot abort the pass and
// take the other deprecation warnings with it — and the table assertion in
// legacyValue keeps the failure local.
func TestScalarWrittenUnderATableNameIsIgnoredNotFatal(t *testing.T) {
	for _, body := range []string{
		"thresholds = 5\n\n[limits]\nverify_unblock_ms = 1234\n",
		"thresholds = [1, 2]\n\n[limits]\nverify_unblock_ms = 1234\n",
		"confidence_thresholds = 5\n",
	} {
		t.Run(strings.SplitN(body, "\n", 2)[0], func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "config.toml")
			if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
				t.Fatal(err)
			}
			// Either a clean parse error or defaults — never a panic, and never
			// a config whose confidence gates silently sit at zero.
			cfg, err := Load(path)
			if err != nil {
				return // rejected outright by the main decode: also fine
			}
			def := Default()
			if cfg.ConfidenceThresholds.Minimum != def.ConfidenceThresholds.Minimum {
				t.Errorf("minimum = %v, want the default %v",
					cfg.ConfidenceThresholds.Minimum, def.ConfidenceThresholds.Minimum)
			}
			if cfg.ConfidenceThresholds.Approval != def.ConfidenceThresholds.Approval {
				t.Errorf("approval = %v, want the default %v",
					cfg.ConfidenceThresholds.Approval, def.ConfidenceThresholds.Approval)
			}
		})
	}
}

func TestSaveRoundTrip(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.toml")
	cfg := Default()
	cfg.ConfidenceThresholds.Choice = 0.88
	cfg.Safety.NeverAutoPatterns = []string{`(?i)restart\s+prod`}
	cfg.Safety.NeverAutoRules = []NeverAutoRule{{
		Pattern: `(?i)compact\s+conversation`, AgentTypes: []string{"codex", "agy"},
	}}
	cfg.Safety.NeverAutoActionRules = []NeverAutoRule{{
		Pattern: `(?i)always allow`, AgentTypes: []string{"agy"},
	}}
	cfg.Safety.EnableNeverAutoActionSeeds = true
	cfg.TaskSources = []TaskSource{{Agent: "a1", Path: "/tmp/tasks.md", NextTaskTemplate: "Do {next_task_content} from {task_list_path}"}}
	if err := Save(path, cfg); err != nil {
		t.Fatal(err)
	}
	got, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if got.ConfidenceThresholds.Choice != 0.88 || len(got.Safety.NeverAutoPatterns) != 1 ||
		len(got.Safety.NeverAutoRules) != 1 || len(got.TaskSources) != 1 {
		t.Errorf("round trip mismatch: %+v", got)
	}
	if len(got.Safety.NeverAutoRules) == 1 && (len(got.Safety.NeverAutoRules[0].AgentTypes) != 2 ||
		got.Safety.NeverAutoRules[0].AgentTypes[1] != "agy") {
		t.Errorf("scoped never-auto rule round trip mismatch: %+v", got.Safety.NeverAutoRules)
	}
	if got.TaskSources[0].NextTaskTemplate != "Do {next_task_content} from {task_list_path}" {
		t.Errorf("next_task_template round trip mismatch: %+v", got.TaskSources[0])
	}
	// A safety key that Save drops is protection silently absent on the next
	// load, and the Safety struct is dense enough with deprecated aliases that
	// nothing else would notice.
	if len(got.Safety.NeverAutoActionRules) != 1 ||
		got.Safety.NeverAutoActionRules[0].Pattern != `(?i)always allow` ||
		len(got.Safety.NeverAutoActionRules[0].AgentTypes) != 1 {
		t.Errorf("never-auto action rule round trip mismatch: %+v", got.Safety.NeverAutoActionRules)
	}
	if !got.Safety.EnableNeverAutoActionSeeds {
		t.Error("enable_never_auto_action_seeds did not survive the round trip")
	}
}

// TestDisabledSeedPatternsRoundTrip pins that per-rule seed disables survive
// Save/Load — the setting that lets an operator silence one over-aggressive
// builtin rule must persist across daemon restarts.
func TestDisabledSeedPatternsRoundTrip(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.toml")
	cfg := Default()
	cfg.Safety.DisabledSeedPatterns = []string{`(?i)\bunrecoverabl[ey]\b`, `(?i)\bDROP\s+TABLE\b`}
	if err := Save(path, cfg); err != nil {
		t.Fatal(err)
	}
	got, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if len(got.Safety.DisabledSeedPatterns) != 2 ||
		got.Safety.DisabledSeedPatterns[0] != `(?i)\bunrecoverabl[ey]\b` ||
		got.Safety.DisabledSeedPatterns[1] != `(?i)\bDROP\s+TABLE\b` {
		t.Errorf("disabled_seed_patterns round trip mismatch: %+v", got.Safety.DisabledSeedPatterns)
	}
}

// TestEmbeddingTimeoutKeysRoundTrip pins the TOML surface an operator edits to
// rescue a large model: the three tunables must parse from a hand-written file
// and survive Save/Load, and an omitted key must stay 0 (the "use the built-in
// default" sentinel) rather than being filled in with a number that would then
// be written back as if it had been chosen.
func TestEmbeddingTimeoutKeysRoundTrip(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.toml")
	if err := os.WriteFile(path, []byte(`
[embedding]
embed_timeout_ms = 8000
warm_timeout_ms = 120000
`), 0o600); err != nil {
		t.Fatal(err)
	}
	got, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if got.Embedding.EmbedTimeoutMs != 8000 || got.Embedding.WarmTimeoutMs != 120000 {
		t.Fatalf("embedding timeout keys not parsed: %+v", got.Embedding)
	}

	out := filepath.Join(t.TempDir(), "saved.toml")
	if err := Save(out, got); err != nil {
		t.Fatal(err)
	}
	back, err := Load(out)
	if err != nil {
		t.Fatal(err)
	}
	if back.Embedding != got.Embedding {
		t.Errorf("round trip mismatch: %+v vs %+v", back.Embedding, got.Embedding)
	}

	// Unset keys stay at the 0 sentinel.
	def, err := Load(filepath.Join(t.TempDir(), "missing.toml"))
	if err != nil {
		t.Fatal(err)
	}
	if def.Embedding.EmbedTimeoutMs != 0 || def.Embedding.WarmTimeoutMs != 0 {
		t.Errorf("unset timeout keys = %+v, want the 0 sentinel", def.Embedding)
	}
}

func TestTaskSourceReviewBeforeAutoSendParsing(t *testing.T) {
	// enable_llm_review_before_auto_send is opt-IN: unset stays nil (which
	// resolves to off), an explicit false is preserved so a source can record
	// the choice, and the renamed `enable_llm_review` key migrates per element
	// (an explicit new key wins over the old one).
	path := filepath.Join(t.TempDir(), "config.toml")
	os.WriteFile(path, []byte(`
[[task_sources]]
agent = "a1"
path = "/tmp/one.md"

[[task_sources]]
agent = "a2"
path = "/tmp/two.md"
enable_llm_review_before_auto_send = false

[[task_sources]]
agent = "a3"
path = "/tmp/three.md"
enable_llm_review = false

[[task_sources]]
agent = "a4"
path = "/tmp/four.md"
enable_llm_review = false
enable_llm_review_before_auto_send = true
`), 0o600)
	cfg, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if len(cfg.TaskSources) != 4 {
		t.Fatalf("want 4 task sources, got %d", len(cfg.TaskSources))
	}
	if cfg.TaskSources[0].EnableLLMReviewBeforeAutoSend != nil {
		t.Errorf("an unset key should stay nil, got %v", *cfg.TaskSources[0].EnableLLMReviewBeforeAutoSend)
	}
	if v := cfg.TaskSources[1].EnableLLMReviewBeforeAutoSend; v == nil || *v {
		t.Errorf("an explicit false should parse as a non-nil false, got %v", v)
	}
	if v := cfg.TaskSources[2].EnableLLMReviewBeforeAutoSend; v == nil || *v {
		t.Errorf("the renamed enable_llm_review should migrate across, got %v", v)
	}
	if v := cfg.TaskSources[3].EnableLLMReviewBeforeAutoSend; v == nil || !*v {
		t.Errorf("an explicit new key must win over the old one, got %v", v)
	}
	for i, src := range cfg.TaskSources {
		if src.DeprecatedEnableLLMReview != nil {
			t.Errorf("source %d: the deprecated key must be cleared after Load", i)
		}
	}
	// A Save re-emits only the new key.
	if err := Save(path, cfg); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(raw), "enable_llm_review_before_auto_send = ") {
		t.Errorf("re-saved config must use the new key: %s", raw)
	}
	// Keys are indented under their table by the encoder, so match anywhere on
	// a line, not just column 0. The old name is a strict prefix of the new
	// one, so anchor on the "=" to avoid matching the new key.
	if regexp.MustCompile(`(?m)^\s*enable_llm_review\s*=`).Match(raw) {
		t.Errorf("re-saved config must drop the retired key: %s", raw)
	}
}

func TestTaskSourceReviewRenameWarns(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.toml")
	os.WriteFile(path, []byte(`
[[task_sources]]
agent = "renamed"
path = "/tmp/one.md"
enable_llm_review = true
max_tasks = 7
`), 0o600)
	cfg, logs, err := loadWithLogs(path)
	if err != nil {
		t.Fatalf("a config using the old key must still load, got error: %v", err)
	}
	for _, want := range []string{"enable_llm_review", "deprecated", "enable_llm_review_before_auto_send"} {
		if !strings.Contains(logs, want) {
			t.Errorf("the rename warning must mention %q, got:\n%s", want, logs)
		}
	}
	src := cfg.TaskSources[0]
	if !src.ReviewBeforeAutoSendEnabled() {
		t.Error("the migrated value must carry across: an operator who asked for review still wants it")
	}
	// A live sibling key in the same table still parsed, proving the migration
	// did not skip the rest of the entry.
	if src.MaxTasks != 7 {
		t.Errorf("max_tasks = %d, want the value from the same table (7)", src.MaxTasks)
	}
	// Saving persists the new spelling, so the warning stops recurring.
	if err := Save(path, cfg); err != nil {
		t.Fatal(err)
	}
	_, logs2, err := loadWithLogs(path)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(logs2, "deprecated") {
		t.Errorf("the migration must persist so the warning stops recurring, got:\n%s", logs2)
	}
}

func TestTaskSourceReviewBeforeAutoSendResolver(t *testing.T) {
	// nil means OFF, and — unlike the pre-#255 resolver — auto-send no longer
	// folds the flag away. The review is a pre-DELIVERY filter that never
	// escalates, so there is nothing left for the old exclusion to prevent.
	yes, no := true, false
	for _, tc := range []struct {
		name     string
		review   *bool
		autoSend bool
		want     bool
	}{
		{"unset is off", nil, false, false},
		{"explicit false is off", &no, false, false},
		{"explicit true is on", &yes, false, true},
		{"auto-send does NOT force it off", &yes, true, true},
		{"unset plus auto-send is off", nil, true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			src := TaskSource{
				EnableLLMReviewBeforeAutoSend: tc.review,
				EnableAutoSendTaskWhenIdle:    tc.autoSend,
			}
			if got := src.ReviewBeforeAutoSendEnabled(); got != tc.want {
				t.Errorf("ReviewBeforeAutoSendEnabled() = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestTaskSourceReviewAndAutoSendCompose(t *testing.T) {
	// The regression this whole change exists to remove: a config setting BOTH
	// keys used to load with a warning and the review forced off. It must now
	// load unchanged, and writes must accept the pair.
	path := filepath.Join(t.TempDir(), "config.toml")
	os.WriteFile(path, []byte(`
[[task_sources]]
agent = "both"
path = "/tmp/one.md"
enable_auto_send_task_when_idle = true
enable_llm_review_before_auto_send = true
`), 0o600)
	cfg, logs, err := loadWithLogs(path)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(logs, "mutually exclusive") {
		t.Errorf("the two keys compose now; Load must not warn about them:\n%s", logs)
	}
	src := cfg.TaskSources[0]
	if !src.ReviewBeforeAutoSendEnabled() {
		t.Error("the review must survive alongside auto-send")
	}
	if !src.EnableAutoSendTaskWhenIdle {
		t.Error("auto-send must survive alongside the review")
	}
	if err := ValidateTaskSource(cfg, src); err != nil {
		t.Errorf("write surfaces must accept the pair, got %v", err)
	}
}

func TestTaskSourceAutoSendWhenIdleParsing(t *testing.T) {
	// enable_auto_send_task_when_idle is opt-IN: an absent key must leave the
	// source on today's event-driven behavior, and Save must not write the key
	// back for sources that never set it.
	path := filepath.Join(t.TempDir(), "config.toml")
	os.WriteFile(path, []byte(`
[[task_sources]]
agent = "a1"
path = "/tmp/one.md"

[[task_sources]]
agent = "a2"
path = "/tmp/two.md"
enable_auto_send_task_when_idle = true
`), 0o600)
	cfg, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if len(cfg.TaskSources) != 2 {
		t.Fatalf("want 2 task sources, got %d", len(cfg.TaskSources))
	}
	if cfg.TaskSources[0].EnableAutoSendTaskWhenIdle {
		t.Error("an unset enable_auto_send_task_when_idle must default to false")
	}
	if !cfg.TaskSources[1].EnableAutoSendTaskWhenIdle {
		t.Error("explicit enable_auto_send_task_when_idle=true did not parse")
	}

	out := filepath.Join(t.TempDir(), "saved.toml")
	if err := Save(out, cfg); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(out)
	if err != nil {
		t.Fatal(err)
	}
	if n := regexp.MustCompile(`(?m)^\s*enable_auto_send_task_when_idle\s*=`).FindAllIndex(raw, -1); len(n) != 1 {
		t.Errorf("want the key emitted once (only for the source that set it), got %d:\n%s", len(n), raw)
	}
	reloaded, err := Load(out)
	if err != nil {
		t.Fatal(err)
	}
	if reloaded.TaskSources[0].EnableAutoSendTaskWhenIdle || !reloaded.TaskSources[1].EnableAutoSendTaskWhenIdle {
		t.Errorf("round-trip lost the flag: %+v", reloaded.TaskSources)
	}
}

func TestTaskSourceMaxTasksParsingAndDefault(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.toml")
	os.WriteFile(path, []byte(`
[[task_sources]]
agent = "a1"
path = "/tmp/one.md"

[[task_sources]]
agent = "a2"
path = "/tmp/two.md"
max_tasks = 5
`), 0o600)
	cfg, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if len(cfg.TaskSources) != 2 {
		t.Fatalf("want 2 task sources, got %d", len(cfg.TaskSources))
	}
	// Unset max_tasks is FILLED with the default at load, so the next Save
	// writes the cap the daemon actually enforces instead of a bare 0 — which
	// reads like "no limit" to anyone opening config.toml.
	if cfg.TaskSources[0].MaxTasks != DefaultMaxTasks {
		t.Errorf("unset max_tasks should be filled with DefaultMaxTasks (%d), got %d", DefaultMaxTasks, cfg.TaskSources[0].MaxTasks)
	}
	if got := cfg.TaskSources[0].MaxTasksLimit(); got != DefaultMaxTasks {
		t.Errorf("unset max_tasks should resolve to DefaultMaxTasks (%d), got %d", DefaultMaxTasks, got)
	}
	// An explicit value parses and is used verbatim.
	if cfg.TaskSources[1].MaxTasks != 5 || cfg.TaskSources[1].MaxTasksLimit() != 5 {
		t.Errorf("explicit max_tasks=5 should parse and resolve to 5, got %d / %d",
			cfg.TaskSources[1].MaxTasks, cfg.TaskSources[1].MaxTasksLimit())
	}
	// A non-positive value falls back to the default (guards a hand-edited 0/-1,
	// and a config built in memory that never went through Load).
	if got := (TaskSource{MaxTasks: -1}).MaxTasksLimit(); got != DefaultMaxTasks {
		t.Errorf("non-positive max_tasks should resolve to DefaultMaxTasks (%d), got %d", DefaultMaxTasks, got)
	}
	// Saving the loaded config writes the filled cap, and the explicit one is
	// left alone.
	if err := Save(path, cfg); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(data), fmt.Sprintf("max_tasks = %d", DefaultMaxTasks)) {
		t.Errorf("saved config should name the default cap explicitly, got:\n%s", data)
	}
	if !strings.Contains(string(data), "max_tasks = 5") {
		t.Errorf("saved config should keep the explicit cap, got:\n%s", data)
	}
}

func TestLoadNeverAutoRulesAndMigrateLegacyIndicators(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.toml")
	os.WriteFile(path, []byte(`
[safety]
never_auto_patterns = ['canonical']
irreversible_indicators = ['(?i)nuke\s+it']

[[safety.never_auto_rules]]
pattern = '(?i)compact\s+the\s+conversation'
agent_types = ["codex", "agy"]

[[safety.indicator_rules]]
pattern = '(?i)squash\s+the\s+timeline'
agents = ["*"]
`), 0o600)
	cfg, logs, err := loadWithLogs(path)
	if err != nil {
		t.Fatal(err)
	}
	for _, deprecated := range []string{"safety.irreversible_indicators", "safety.indicator_rules"} {
		if !strings.Contains(logs, deprecated) || !strings.Contains(logs, "deprecated") {
			t.Errorf("migration warning for %s missing: %q", deprecated, logs)
		}
	}
	if len(cfg.Safety.NeverAutoPatterns) != 2 || cfg.Safety.NeverAutoPatterns[1] != `(?i)nuke\s+it` {
		t.Errorf("legacy flat indicator not merged: %+v", cfg.Safety.NeverAutoPatterns)
	}
	if len(cfg.Safety.NeverAutoRules) != 2 {
		t.Fatalf("expected 2 unified rules, got %+v", cfg.Safety.NeverAutoRules)
	}
	r := cfg.Safety.NeverAutoRules[0]
	if r.Pattern != `(?i)compact\s+the\s+conversation` || len(r.AgentTypes) != 2 || r.AgentTypes[1] != "agy" {
		t.Errorf("scoped rule mismatch: %+v", r)
	}
	if cfg.Safety.NeverAutoRules[1].AgentTypes[0] != "*" {
		t.Errorf("legacy wildcard rule mismatch: %+v", cfg.Safety.NeverAutoRules[1])
	}
	if cfg.Safety.DeprecatedIrreversibleIndicators != nil || cfg.Safety.DeprecatedIndicatorRules != nil {
		t.Error("legacy indicator fields must be cleared after migration")
	}
	if err := Save(path, cfg); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	text := string(data)
	if strings.Contains(text, "irreversible_indicators") || strings.Contains(text, "indicator_rules") {
		t.Fatalf("saved config must drop legacy indicator keys:\n%s", text)
	}
	if !strings.Contains(text, "never_auto_patterns") || !strings.Contains(text, "never_auto_rules") {
		t.Fatalf("saved config missing unified never-auto keys:\n%s", text)
	}
}

func setHome(t *testing.T, home string) {
	t.Helper()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home) // windows home
	t.Setenv("XDG_CONFIG_HOME", "")
	t.Setenv("XDG_STATE_HOME", "")
	t.Setenv("HERDR_PLUGIN_CONFIG_DIR", "")
	t.Setenv("HERDR_PLUGIN_STATE_DIR", "")
}

func TestResolvePathsPriorityOrder(t *testing.T) {
	home := t.TempDir()
	setHome(t, home)

	// 3) No herdr install: standalone fallback, created on demand.
	p, err := ResolvePaths()
	if err != nil {
		t.Fatal(err)
	}
	wantCfg := filepath.Join(home, ".config", "herd-auto-prompter")
	wantState := filepath.Join(home, ".local", "state", "herd-auto-prompter")
	if p.ConfigDir != wantCfg || p.StateDir != wantState {
		t.Fatalf("standalone fallback: %+v", p)
	}
	if _, err := os.Stat(p.ConfigDir); err != nil {
		t.Errorf("fallback config dir should be created: %v", err)
	}

	// 2) Herdr's plugin dirs exist: auto-detected, so a shell-run hap
	// operates on the same instance the daemon uses.
	herdrCfg := filepath.Join(home, ".config", "herdr", "plugins", "config", "herd-auto-prompter")
	herdrState := filepath.Join(home, ".local", "state", "herdr", "plugins", "herd-auto-prompter")
	for _, d := range []string{herdrCfg, herdrState} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	p, err = ResolvePaths()
	if err != nil {
		t.Fatal(err)
	}
	if p.ConfigDir != herdrCfg || p.StateDir != herdrState {
		t.Fatalf("herdr dirs should be detected, got %+v", p)
	}

	// A file at the candidate path is not a directory — not detected.
	badHome := t.TempDir()
	setHome(t, badHome)
	notDir := filepath.Join(badHome, ".local", "state", "herdr", "plugins")
	if err := os.MkdirAll(notDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(notDir, "herd-auto-prompter"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	p, err = ResolvePaths()
	if err != nil {
		t.Fatal(err)
	}
	if p.StateDir != filepath.Join(badHome, ".local", "state", "herd-auto-prompter") {
		t.Fatalf("a non-directory candidate must not be detected, got %s", p.StateDir)
	}

	// 1) The herdr-injected env vars always win over detection.
	setHome(t, home)
	envCfg := filepath.Join(t.TempDir(), "cfg")
	envState := filepath.Join(t.TempDir(), "state")
	t.Setenv("HERDR_PLUGIN_CONFIG_DIR", envCfg)
	t.Setenv("HERDR_PLUGIN_STATE_DIR", envState)
	p, err = ResolvePaths()
	if err != nil {
		t.Fatal(err)
	}
	if p.ConfigDir != envCfg || p.StateDir != envState {
		t.Fatalf("env vars must take priority, got %+v", p)
	}
}

func TestResolvePathsHerdrDirsAdoptedAsAPair(t *testing.T) {
	// Only ONE of herdr's dirs existing must still adopt the herdr layout
	// for BOTH — mixing a herdr config dir with a standalone state dir
	// would point the TUI/CLI at a different DB than the daemon's.
	for _, only := range []string{"config", "state"} {
		home := t.TempDir()
		setHome(t, home)
		herdrCfg := filepath.Join(home, ".config", "herdr", "plugins", "config", "herd-auto-prompter")
		herdrState := filepath.Join(home, ".local", "state", "herdr", "plugins", "herd-auto-prompter")
		seed := herdrCfg
		if only == "state" {
			seed = herdrState
		}
		if err := os.MkdirAll(seed, 0o700); err != nil {
			t.Fatal(err)
		}
		p, err := ResolvePaths()
		if err != nil {
			t.Fatal(err)
		}
		if p.ConfigDir != herdrCfg || p.StateDir != herdrState {
			t.Fatalf("only-%s-exists must adopt the full herdr layout, got %+v", only, p)
		}
		// The missing sibling is created so both dirs are usable.
		if _, err := os.Stat(herdrCfg); err != nil {
			t.Errorf("missing sibling should be created: %v", err)
		}
		if _, err := os.Stat(herdrState); err != nil {
			t.Errorf("missing sibling should be created: %v", err)
		}
	}
}

func TestResolvePathsNoCreateComputesButCreatesNothing(t *testing.T) {
	home := t.TempDir()
	setHome(t, home)

	p, err := ResolvePathsNoCreate()
	if err != nil {
		t.Fatal(err)
	}
	// Same standalone resolution as ResolvePaths...
	wantCfg := filepath.Join(home, ".config", "herd-auto-prompter")
	wantState := filepath.Join(home, ".local", "state", "herd-auto-prompter")
	if p.ConfigDir != wantCfg || p.StateDir != wantState {
		t.Fatalf("no-create resolution must match ResolvePaths, got %+v", p)
	}
	// ...but no directory is created — the diagnostics stay side-effect-free
	// and usable even under an unwritable parent.
	for _, dir := range []string{p.ConfigDir, p.StateDir} {
		if _, err := os.Stat(dir); !os.IsNotExist(err) {
			t.Errorf("ResolvePathsNoCreate must not create %s (stat err=%v)", dir, err)
		}
	}
}

func TestResolvePathsHonorsXDGBases(t *testing.T) {
	home := t.TempDir()
	setHome(t, home)
	xdgCfg := filepath.Join(t.TempDir(), "xdg-config")
	xdgState := filepath.Join(t.TempDir(), "xdg-state")
	t.Setenv("XDG_CONFIG_HOME", xdgCfg)
	t.Setenv("XDG_STATE_HOME", xdgState)

	// Detection probes under the XDG bases (where herdr itself would live).
	herdrCfg := filepath.Join(xdgCfg, "herdr", "plugins", "config", "herd-auto-prompter")
	if err := os.MkdirAll(herdrCfg, 0o700); err != nil {
		t.Fatal(err)
	}
	p, err := ResolvePaths()
	if err != nil {
		t.Fatal(err)
	}
	if p.ConfigDir != herdrCfg {
		t.Errorf("detection should probe XDG_CONFIG_HOME, got %s", p.ConfigDir)
	}
	if p.StateDir != filepath.Join(xdgState, "herdr", "plugins", "herd-auto-prompter") {
		t.Errorf("state should pair under XDG_STATE_HOME, got %s", p.StateDir)
	}
}

func TestPaneExcerptCharsDefaultsAndOverride(t *testing.T) {
	// Omitted → 5000-char default; explicit value honored; zero restored.
	path := filepath.Join(t.TempDir(), "config.toml")
	os.WriteFile(path, []byte("[llm]\ncommand = [\"claude\"]\n"), 0o600)
	cfg, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.LLM.PaneExcerptChars != 5000 {
		t.Errorf("default pane_excerpt_chars = %d, want 5000", cfg.LLM.PaneExcerptChars)
	}

	os.WriteFile(path, []byte("[llm]\npane_excerpt_chars = 800\n"), 0o600)
	if cfg, err = Load(path); err != nil {
		t.Fatal(err)
	}
	if cfg.LLM.PaneExcerptChars != 800 {
		t.Errorf("explicit pane_excerpt_chars lost: %d", cfg.LLM.PaneExcerptChars)
	}

	os.WriteFile(path, []byte("[llm]\npane_excerpt_chars = 0\n"), 0o600)
	if cfg, err = Load(path); err != nil {
		t.Fatal(err)
	}
	if cfg.LLM.PaneExcerptChars != 5000 {
		t.Errorf("zero should restore the default, got %d", cfg.LLM.PaneExcerptChars)
	}
}

func TestTUIContentLimitsParsed(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.toml")
	os.WriteFile(path, []byte("[tui]\nmax_content_width = 140\nmax_content_height = 12\n"), 0o600)
	cfg, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.TUI.MaxContentWidth != 140 {
		t.Errorf("max_content_width = %d, want 140", cfg.TUI.MaxContentWidth)
	}
	if cfg.TUI.MaxContentHeight != 12 {
		t.Errorf("max_content_height = %d, want 12", cfg.TUI.MaxContentHeight)
	}
	// Omitted → 0 (meaning full width and unlimited preview height).
	os.WriteFile(path, []byte("[learning]\ngraduation_n = 5\n"), 0o600)
	if cfg, _ = Load(path); cfg.TUI.MaxContentWidth != 0 || cfg.TUI.MaxContentHeight != 0 {
		t.Errorf("omitted content limits should default to 0, got %+v", cfg.TUI)
	}
}

func TestTUIThemeAndPaletteParsed(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.toml")
	os.WriteFile(path, []byte(`[tui]
theme = "dark"
max_content_width = 120

[tui.palette]
title = "99"
error = "#ff5faf"
`), 0o600)
	cfg, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.TUI.Theme != "dark" {
		t.Errorf("theme = %q, want dark", cfg.TUI.Theme)
	}
	if cfg.TUI.MaxContentWidth != 120 {
		t.Errorf("max_content_width = %d, want 120", cfg.TUI.MaxContentWidth)
	}
	if cfg.TUI.Palette.Title != "99" || cfg.TUI.Palette.Error != "#ff5faf" {
		t.Errorf("palette overrides lost: %+v", cfg.TUI.Palette)
	}
	// Unset roles stay empty (inherit the theme's value at render time).
	if cfg.TUI.Palette.Section != "" || cfg.TUI.Palette.OK != "" ||
		cfg.TUI.Palette.Paused != "" || cfg.TUI.Palette.Running != "" ||
		cfg.TUI.Palette.Help != "" {
		t.Errorf("unset palette roles must stay empty: %+v", cfg.TUI.Palette)
	}
}

func TestTUIThemeBackwardCompat(t *testing.T) {
	// CR-029: pre-theming config files keep loading unchanged.
	path := filepath.Join(t.TempDir(), "config.toml")

	// Legacy [tui] section with only max_content_width.
	os.WriteFile(path, []byte("[tui]\nmax_content_width = 140\n"), 0o600)
	cfg, err := Load(path)
	if err != nil {
		t.Fatalf("legacy [tui] file must load: %v", err)
	}
	if cfg.TUI.MaxContentWidth != 140 {
		t.Errorf("max_content_width = %d, want 140", cfg.TUI.MaxContentWidth)
	}
	if cfg.TUI.Theme != "" {
		t.Errorf("legacy file must leave theme empty, got %q", cfg.TUI.Theme)
	}
	if cfg.TUI.Palette != (PaletteOverrides{}) {
		t.Errorf("legacy file must leave palette zero, got %+v", cfg.TUI.Palette)
	}

	// No [tui] section at all.
	os.WriteFile(path, []byte("[learning]\ngraduation_n = 5\n"), 0o600)
	if cfg, err = Load(path); err != nil {
		t.Fatalf("file without [tui] must load: %v", err)
	}
	if cfg.TUI.MaxContentWidth != 0 || cfg.TUI.MaxContentHeight != 0 || cfg.TUI.Theme != "" ||
		cfg.TUI.Palette != (PaletteOverrides{}) {
		t.Errorf("missing [tui] must default to zero TUI config, got %+v", cfg.TUI)
	}
}

func TestRewriteActionConfigKeys(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.toml")

	// Omitted entirely: the review is off, template empty (domain resolves
	// the default).
	os.WriteFile(path, []byte("[llm]\ncommand = [\"claude\"]\n"), 0o600)
	cfg, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.LLM.EnableRewriteAction {
		t.Error("enable_rewrite_action must default to false")
	}
	if cfg.LLM.RewriteActionFallbackTemplate != "" {
		t.Errorf("fallback template should stay empty (domain default applies), got %q", cfg.LLM.RewriteActionFallbackTemplate)
	}

	// Explicit values are honored verbatim and survive a round trip.
	os.WriteFile(path, []byte(`[llm]
command = ["claude"]
enable_rewrite_action = true
rewrite_action_fallback_template = "Do this: {original_text}"
`), 0o600)
	if cfg, err = Load(path); err != nil {
		t.Fatal(err)
	}
	if !cfg.LLM.EnableRewriteAction {
		t.Error("enable_rewrite_action = true lost")
	}
	if cfg.LLM.RewriteActionFallbackTemplate != "Do this: {original_text}" {
		t.Errorf("fallback template lost: %q", cfg.LLM.RewriteActionFallbackTemplate)
	}
	if err := Save(path, cfg); err != nil {
		t.Fatal(err)
	}
	rt, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if !rt.LLM.EnableRewriteAction || rt.LLM.RewriteActionFallbackTemplate != "Do this: {original_text}" {
		t.Errorf("round trip lost rewrite-action keys: %+v", rt.LLM)
	}
}

func TestRunInAgentCwdConfigKey(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.toml")

	// Omitted: the CLI runs in the agent's directory. Load materializes the
	// default so a saved config names the behavior it is running under.
	os.WriteFile(path, []byte("[llm]\ncommand = [\"claude\"]\n"), 0o600)
	cfg, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if !cfg.RunLLMInAgentCwd() {
		t.Error("run_in_agent_cwd must default to true")
	}
	if cfg.LLM.RunInAgentCwd == nil {
		t.Error("Load must materialize the default so a Save names it")
	}

	// A config built in memory gets the default without Load having run — the
	// accessor, not the pointer, is what callers read.
	if !(Config{}).RunLLMInAgentCwd() {
		t.Error("an unset pointer must read as the default, not as false")
	}
	if !Default().RunLLMInAgentCwd() {
		t.Error("Default() must run in the agent's cwd")
	}

	// An explicit false is honored and survives a Save round trip — the whole
	// reason the field is a pointer.
	os.WriteFile(path, []byte("[llm]\ncommand = [\"claude\"]\nrun_in_agent_cwd = false\n"), 0o600)
	if cfg, err = Load(path); err != nil {
		t.Fatal(err)
	}
	if cfg.RunLLMInAgentCwd() {
		t.Error("run_in_agent_cwd = false lost on Load")
	}
	if err := Save(path, cfg); err != nil {
		t.Fatal(err)
	}
	rt, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if rt.RunLLMInAgentCwd() {
		t.Error("run_in_agent_cwd = false lost on the Save round trip")
	}
}

func TestRewriteFallbackTemplateLegacyKeyMigrates(t *testing.T) {
	// The renamed rewrite_fallback_template seeds the new key on Load (with
	// a warning), an explicit new key wins, and a Save re-emits only the new
	// key.
	path := filepath.Join(t.TempDir(), "config.toml")
	os.WriteFile(path, []byte("[llm]\nrewrite_fallback_template = \"Old: {original_text}\"\n"), 0o600)
	cfg, logs, err := loadWithLogs(path)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.LLM.RewriteActionFallbackTemplate != "Old: {original_text}" {
		t.Errorf("legacy template should migrate, got %q", cfg.LLM.RewriteActionFallbackTemplate)
	}
	if cfg.LLM.DeprecatedRewriteFallbackTemplate != "" {
		t.Error("deprecated field must be cleared after Load")
	}
	if !strings.Contains(logs, "rewrite_fallback_template") || !strings.Contains(logs, "deprecated") {
		t.Errorf("migration should warn about the deprecated key, logs: %s", logs)
	}
	if err := Save(path, cfg); err != nil {
		t.Fatal(err)
	}
	raw, _ := os.ReadFile(path)
	if !strings.Contains(string(raw), "rewrite_action_fallback_template") ||
		regexp.MustCompile(`(?m)^\s*rewrite_fallback_template\s*=`).Match(raw) {
		t.Errorf("re-saved config must carry only the new key: %s", raw)
	}

	// An explicit new key wins over the legacy one.
	os.WriteFile(path, []byte(`[llm]
rewrite_fallback_template = "Old: {original_text}"
rewrite_action_fallback_template = "New: {original_text}"
`), 0o600)
	if cfg, err = Load(path); err != nil {
		t.Fatal(err)
	}
	if cfg.LLM.RewriteActionFallbackTemplate != "New: {original_text}" {
		t.Errorf("explicit new key must win, got %q", cfg.LLM.RewriteActionFallbackTemplate)
	}
}

func TestRemovedRewriteKeysWarnAndDrop(t *testing.T) {
	// The dedicated rewrite CLI keys are gone: they load without error, warn
	// once (naming the replacement), never enable the review, and a Save
	// drops them.
	path := filepath.Join(t.TempDir(), "config.toml")
	os.WriteFile(path, []byte(`[llm]
command = ["claude"]
rewrite_command = ["claude", "-p", "rewrite: {text}"]
rewrite_command_start = ["claude", "-p", "first: {text}"]
rewrite_timeout_seconds = 30
`), 0o600)
	cfg, logs, err := loadWithLogs(path)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.LLM.EnableRewriteAction {
		t.Error("removed keys must NOT auto-enable the action review")
	}
	if !strings.Contains(logs, "rewrite_command") || !strings.Contains(logs, "enable_rewrite_action") {
		t.Errorf("load should warn about removed keys and name the replacement, logs: %s", logs)
	}
	if err := Save(path, cfg); err != nil {
		t.Fatal(err)
	}
	raw, _ := os.ReadFile(path)
	for _, gone := range []string{"rewrite_command", "rewrite_timeout_seconds"} {
		if strings.Contains(string(raw), gone) {
			t.Errorf("re-saved config must drop removed key %q: %s", gone, raw)
		}
	}
}

func TestGenerateTaskConfigKeys(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.toml")

	// Omitted entirely: command disabled, timeout inherits the consult
	// timeout (resolved at use time, never materialized into the file).
	os.WriteFile(path, []byte("[llm]\ncommand = [\"claude\"]\n"), 0o600)
	cfg, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if len(cfg.LLM.GenerateTaskCommand) != 0 {
		t.Errorf("task_generate_command should default empty, got %v", cfg.LLM.GenerateTaskCommand)
	}
	if cfg.LLM.GenerateTaskTimeoutSeconds != 0 {
		t.Errorf("omitted generate-task timeout should stay 0 (inherit at use time), got %d", cfg.LLM.GenerateTaskTimeoutSeconds)
	}
	if cfg.GenerateTaskTimeout() != 60*time.Second {
		t.Errorf("GenerateTaskTimeout() = %v, want inherited default 60s", cfg.GenerateTaskTimeout())
	}

	// Omitted timeout inherits a CUSTOM consult timeout, and Save must not
	// freeze that inheritance into the file.
	os.WriteFile(path, []byte("[llm]\ntimeout_seconds = 120\n"), 0o600)
	if cfg, err = Load(path); err != nil {
		t.Fatal(err)
	}
	if cfg.GenerateTaskTimeout() != 120*time.Second {
		t.Errorf("GenerateTaskTimeout() = %v, want inherited 120s", cfg.GenerateTaskTimeout())
	}
	if err := Save(path, cfg); err != nil {
		t.Fatal(err)
	}
	if cfg, err = Load(path); err != nil {
		t.Fatal(err)
	}
	if cfg.LLM.GenerateTaskTimeoutSeconds != 0 || cfg.GenerateTaskTimeout() != 120*time.Second {
		t.Errorf("Save must not freeze the inherited timeout: raw=%d effective=%v",
			cfg.LLM.GenerateTaskTimeoutSeconds, cfg.GenerateTaskTimeout())
	}

	// Explicit values are honored verbatim and survive a round trip.
	os.WriteFile(path, []byte(`[llm]
timeout_seconds = 120
task_generate_command = ["claude", "-p", "suggest a task for {agent_name}"]
task_generate_timeout_seconds = 45
`), 0o600)
	if cfg, err = Load(path); err != nil {
		t.Fatal(err)
	}
	if len(cfg.LLM.GenerateTaskCommand) != 3 || cfg.LLM.GenerateTaskCommand[2] != "suggest a task for {agent_name}" {
		t.Errorf("task_generate_command lost: %v", cfg.LLM.GenerateTaskCommand)
	}
	if cfg.LLM.GenerateTaskTimeoutSeconds != 45 || cfg.GenerateTaskTimeout() != 45*time.Second {
		t.Errorf("explicit generate-task timeout lost: raw=%d effective=%v",
			cfg.LLM.GenerateTaskTimeoutSeconds, cfg.GenerateTaskTimeout())
	}
	if err := Save(path, cfg); err != nil {
		t.Fatal(err)
	}
	rt, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if len(rt.LLM.GenerateTaskCommand) != 3 || rt.LLM.GenerateTaskTimeoutSeconds != 45 {
		t.Errorf("round trip lost generate-task keys: %+v", rt.LLM)
	}
}

// TestLearnFromUserConfigKeys pins llm.learn_from_user_command and its timeout:
// omitted means the feature is off, the timeout inherits timeout_seconds
// without being frozen into the file, and explicit values survive a round trip.
func TestLearnFromUserConfigKeys(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.toml")

	// Omitted entirely: the feature is disabled and the timeout inherits the
	// consult timeout, resolved at use time rather than materialized.
	os.WriteFile(path, []byte("[llm]\ncommand = [\"claude\"]\n"), 0o600)
	cfg, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if len(cfg.LLM.LearnFromUserCommand) != 0 {
		t.Errorf("learn_from_user_command should default empty, got %v", cfg.LLM.LearnFromUserCommand)
	}
	if cfg.LLM.LearnFromUserTimeoutSeconds != 0 {
		t.Errorf("omitted learn timeout should stay 0 (inherit at use time), got %d", cfg.LLM.LearnFromUserTimeoutSeconds)
	}
	if cfg.LearnFromUserTimeout() != 60*time.Second {
		t.Errorf("LearnFromUserTimeout() = %v, want inherited default 60s", cfg.LearnFromUserTimeout())
	}

	// An omitted timeout inherits a CUSTOM consult timeout, and Save must not
	// freeze that inheritance into the file.
	os.WriteFile(path, []byte("[llm]\ntimeout_seconds = 120\n"), 0o600)
	if cfg, err = Load(path); err != nil {
		t.Fatal(err)
	}
	if cfg.LearnFromUserTimeout() != 120*time.Second {
		t.Errorf("LearnFromUserTimeout() = %v, want inherited 120s", cfg.LearnFromUserTimeout())
	}
	if err := Save(path, cfg); err != nil {
		t.Fatal(err)
	}
	if cfg, err = Load(path); err != nil {
		t.Fatal(err)
	}
	if cfg.LLM.LearnFromUserTimeoutSeconds != 0 || cfg.LearnFromUserTimeout() != 120*time.Second {
		t.Errorf("Save must not freeze the inherited timeout: raw=%d effective=%v",
			cfg.LLM.LearnFromUserTimeoutSeconds, cfg.LearnFromUserTimeout())
	}

	// Explicit values are honored verbatim and survive a round trip, including
	// the per-command environment.
	os.WriteFile(path, []byte(`[llm]
timeout_seconds = 120
learn_from_user_command = ["claude", "-p", "lesson for {agent_name}: {correction}"]
learn_from_user_timeout_seconds = 90
learn_from_user_command_env_file = "/etc/hap/learn.env"

[llm.learn_from_user_command_env]
ANTHROPIC_MODEL = "haiku"
`), 0o600)
	if cfg, err = Load(path); err != nil {
		t.Fatal(err)
	}
	if len(cfg.LLM.LearnFromUserCommand) != 3 || cfg.LLM.LearnFromUserCommand[2] != "lesson for {agent_name}: {correction}" {
		t.Errorf("learn_from_user_command lost: %v", cfg.LLM.LearnFromUserCommand)
	}
	if cfg.LLM.LearnFromUserTimeoutSeconds != 90 || cfg.LearnFromUserTimeout() != 90*time.Second {
		t.Errorf("explicit learn timeout lost: raw=%d effective=%v",
			cfg.LLM.LearnFromUserTimeoutSeconds, cfg.LearnFromUserTimeout())
	}
	if cfg.LLM.LearnFromUserEnvFile != "/etc/hap/learn.env" {
		t.Errorf("learn_from_user_command_env_file lost: %q", cfg.LLM.LearnFromUserEnvFile)
	}
	if cfg.LLM.LearnFromUserEnv["ANTHROPIC_MODEL"] != "haiku" {
		t.Errorf("learn_from_user_command_env lost: %v", cfg.LLM.LearnFromUserEnv)
	}
	if err := Save(path, cfg); err != nil {
		t.Fatal(err)
	}
	rt, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if len(rt.LLM.LearnFromUserCommand) != 3 || rt.LLM.LearnFromUserTimeoutSeconds != 90 ||
		rt.LLM.LearnFromUserEnvFile != "/etc/hap/learn.env" ||
		rt.LLM.LearnFromUserEnv["ANTHROPIC_MODEL"] != "haiku" {
		t.Errorf("round trip lost learn-from-user keys: %+v", rt.LLM)
	}

	// The env scope is reported alongside the other four, names only.
	summaries := rt.LLM.EnvSummaries()
	var found *LLMEnvSummary
	for i := range summaries {
		if summaries[i].Scope == "learn_from_user_command" {
			found = &summaries[i]
		}
	}
	if found == nil {
		t.Fatalf("EnvSummaries() omits the learn_from_user_command scope: %+v", summaries)
	}
	if len(found.Keys) != 1 || found.Keys[0] != "ANTHROPIC_MODEL" || found.File != "/etc/hap/learn.env" {
		t.Errorf("learn env summary wrong: %+v", *found)
	}
}

// TestNoCommandHasAStartVariance pins the removal of the whole `*_start`
// family: no LLM command selects a different argv template on an agent's first
// interaction any more, so no field may declare one — not command_start, not
// task_generate_command_start, and not the learn_from_user_command_start that
// was never there. A refactor that reintroduces one by symmetry should have to
// delete this test on purpose.
func TestNoCommandHasAStartVariance(t *testing.T) {
	for _, f := range reflect.VisibleFields(reflect.TypeFor[LLM]()) {
		name, _, _ := strings.Cut(f.Tag.Get("toml"), ",")
		if strings.HasSuffix(name, "_start") || strings.Contains(name, "_start_env") {
			t.Errorf("field %s declares removed key %q", f.Name, name)
		}
	}
}

// TestRemovedStartCommandKeysWarnAndDrop pins what happens to a config that
// still carries the removed `*_start` family: it loads without error, warns
// naming the survivors, populates nothing, and a Save drops the key.
//
// One config PER KEY, deliberately: the Load-time check is one `||` chain over
// six probes, so a single config carrying all six passes even if five of the
// toml tags are misspelled.
func TestRemovedStartCommandKeysWarnAndDrop(t *testing.T) {
	for _, tc := range []struct {
		key  string
		body string
	}{
		{"command_start", `command_start = ["claude", "-p", "first: {agent_name}"]`},
		{"command_start_env_file", `command_start_env_file = "/etc/hap/start.env"`},
		{"task_generate_command_start", `task_generate_command_start = ["claude", "-p", "first task"]`},
		{"task_generate_command_start_env_file", `task_generate_command_start_env_file = "/etc/hap/tg_start.env"`},
		{"command_start_env", "[llm.command_start_env]\nANTHROPIC_API_KEY = \"sk-start\""},
		{"task_generate_command_start_env", "[llm.task_generate_command_start_env]\nANTHROPIC_API_KEY = \"sk-tg\""},
	} {
		t.Run(tc.key, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "config.toml")
			// The scalar keys must precede any inline table, so the survivors
			// are written first and the case body appended.
			body := "[llm]\ncommand = [\"claude\", \"-p\", \"ongoing\"]\n" +
				"task_generate_command = [\"claude\", \"-p\", \"suggest\"]\n" + tc.body + "\n"
			if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
				t.Fatal(err)
			}
			cfg, logs, err := loadWithLogs(path)
			if err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(logs, "command_start") {
				t.Errorf("load did not warn about removed key %s, logs: %s", tc.key, logs)
			}
			// The surviving commands are untouched by their removed twins.
			if len(cfg.LLM.Command) != 3 || cfg.LLM.Command[2] != "ongoing" {
				t.Errorf("llm.command lost: %v", cfg.LLM.Command)
			}
			if len(cfg.LLM.GenerateTaskCommand) != 3 {
				t.Errorf("llm.task_generate_command lost: %v", cfg.LLM.GenerateTaskCommand)
			}
			// A Save rewrites the file without the removed key.
			if err := Save(path, cfg); err != nil {
				t.Fatal(err)
			}
			saved, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			if strings.Contains(string(saved), tc.key) {
				t.Errorf("Save kept removed key %q:\n%s", tc.key, saved)
			}
		})
	}
}

func TestEmbeddingDefaultsAndOverride(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.toml")

	// Omitted section → enabled with documented defaults.
	cfg, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Embedding.Disabled {
		t.Error("embedding should default to enabled")
	}
	if cfg.Embedding.SimilarityThreshold != 0.90 {
		t.Errorf("default similarity_threshold = %v, want 0.90", cfg.Embedding.SimilarityThreshold)
	}
	if cfg.Embedding.BM25MinScore != 0.35 {
		t.Errorf("default bm25_min_score = %v, want 0.35", cfg.Embedding.BM25MinScore)
	}
	// The high bar must default ABOVE bm25_min_score or it does nothing: it can
	// only tighten, and the daemon ignores a value at or below the low bar.
	if cfg.Embedding.BM25HighBarScore != 0.70 {
		t.Errorf("default bm25_highbar_score = %v, want 0.70", cfg.Embedding.BM25HighBarScore)
	}
	if cfg.Embedding.BM25HighBarScore <= cfg.Embedding.BM25MinScore {
		t.Errorf("default bm25_highbar_score (%v) must exceed bm25_min_score (%v), "+
			"or the strict path is silently inert",
			cfg.Embedding.BM25HighBarScore, cfg.Embedding.BM25MinScore)
	}

	// Explicit values honored, including a custom model path. A removed
	// `gpu_layers` key is ignored (embedding is strictly CPU-only), not an error.
	os.WriteFile(path, []byte(
		"[embedding]\ndisabled = true\nmodel_path = \"/models/custom.gguf\"\nsimilarity_threshold = 0.75\nbm25_min_score = 0.5\nbm25_highbar_score = 0.8\ngpu_layers = 8\n"), 0o600)
	if cfg, err = Load(path); err != nil {
		t.Fatal(err)
	}
	if !cfg.Embedding.Disabled || cfg.Embedding.ModelPath != "/models/custom.gguf" ||
		cfg.Embedding.SimilarityThreshold != 0.75 || cfg.Embedding.BM25MinScore != 0.5 ||
		cfg.Embedding.BM25HighBarScore != 0.8 {
		t.Errorf("explicit embedding values lost: %+v", cfg.Embedding)
	}

	// Out-of-range numerics restore defaults.
	os.WriteFile(path, []byte(
		"[embedding]\nsimilarity_threshold = 1.5\nbm25_min_score = 1.5\nbm25_highbar_score = 1.5\n"), 0o600)
	if cfg, err = Load(path); err != nil {
		t.Fatal(err)
	}
	if cfg.Embedding.SimilarityThreshold != 0.90 || cfg.Embedding.BM25MinScore != 0.35 ||
		cfg.Embedding.BM25HighBarScore != 0.70 {
		t.Errorf("out-of-range embedding values should restore defaults: %+v", cfg.Embedding)
	}
}

func TestDeprecatedAllowlistPatternsAliasMerges(t *testing.T) {
	// Pre-rename configs keep working: `allowlist_patterns` loads into
	// NeverAutoPatterns (deduped against the new key) and is cleared, so a
	// later Save migrates the file to `never_auto_patterns` only.
	path := filepath.Join(t.TempDir(), "config.toml")
	toml := `[safety]
never_auto_patterns = ['keep-me', 'both-keys']
allowlist_patterns = ['legacy-only', 'both-keys']
`
	if err := os.WriteFile(path, []byte(toml), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"keep-me", "both-keys", "legacy-only"}
	if len(cfg.Safety.NeverAutoPatterns) != len(want) {
		t.Fatalf("merged patterns = %v, want %v", cfg.Safety.NeverAutoPatterns, want)
	}
	for i, p := range want {
		if cfg.Safety.NeverAutoPatterns[i] != p {
			t.Errorf("pattern[%d] = %q, want %q", i, cfg.Safety.NeverAutoPatterns[i], p)
		}
	}
	if cfg.Safety.DeprecatedAllowlistPatterns != nil {
		t.Error("deprecated field must be cleared after the merge")
	}

	// Save migrates the file: new key present, old key gone.
	if err := Save(path, cfg); err != nil {
		t.Fatal(err)
	}
	data, _ := os.ReadFile(path)
	if !strings.Contains(string(data), "never_auto_patterns") {
		t.Error("saved config must use never_auto_patterns")
	}
	if strings.Contains(string(data), "allowlist_patterns") {
		t.Errorf("saved config must not re-emit the deprecated key:\n%s", data)
	}
}

func TestDeprecatedAllowlistPatternsOnlyKeyStillLoads(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.toml")
	toml := "[safety]\nallowlist_patterns = ['legacy']\n"
	if err := os.WriteFile(path, []byte(toml), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if len(cfg.Safety.NeverAutoPatterns) != 1 || cfg.Safety.NeverAutoPatterns[0] != "legacy" {
		t.Fatalf("legacy-only config must load patterns, got %v", cfg.Safety.NeverAutoPatterns)
	}
}

func TestDeprecatedAllowlistPatternsEmptySliceMigrates(t *testing.T) {
	// `allowlist_patterns = []` (the old sample config) decodes to a
	// non-nil empty slice; it must still be cleared so Save never re-emits
	// the deprecated key.
	path := filepath.Join(t.TempDir(), "config.toml")
	if err := os.WriteFile(path, []byte("[safety]\nallowlist_patterns = []\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Safety.DeprecatedAllowlistPatterns != nil {
		t.Error("empty deprecated slice must be cleared on load")
	}
	if err := Save(path, cfg); err != nil {
		t.Fatal(err)
	}
	data, _ := os.ReadFile(path)
	if strings.Contains(string(data), "allowlist_patterns") {
		t.Errorf("saved config must not re-emit the deprecated key:\n%s", data)
	}
}

func TestDisableNeverAutoSeedPatternsMigration(t *testing.T) {
	cases := []struct {
		name string
		toml string
		want bool
	}{
		{"legacy true migrates", "[safety]\ndisable_seed = true\n", true},
		{"legacy false migrates", "[safety]\ndisable_seed = false\n", false},
		{"canonical true loads", "[safety]\ndisable_never_auto_seed_patterns = true\n", true},
		{"canonical false wins over legacy true", "[safety]\ndisable_seed = true\ndisable_never_auto_seed_patterns = false\n", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "config.toml")
			if err := os.WriteFile(path, []byte(tc.toml), 0o600); err != nil {
				t.Fatal(err)
			}
			cfg, logs, err := loadWithLogs(path)
			if err != nil {
				t.Fatal(err)
			}
			if strings.Contains(tc.toml, "disable_seed") && !strings.Contains(logs, "deprecated") {
				t.Errorf("legacy disable_seed warning missing: %q", logs)
			}
			if cfg.Safety.DisableNeverAutoSeedPatterns != tc.want {
				t.Errorf("disable_never_auto_seed_patterns = %v, want %v", cfg.Safety.DisableNeverAutoSeedPatterns, tc.want)
			}
			if cfg.Safety.DeprecatedDisableSeed != nil {
				t.Error("deprecated disable_seed field must be cleared after load")
			}
			if err := Save(path, cfg); err != nil {
				t.Fatal(err)
			}
			data, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			text := string(data)
			if strings.Contains(text, "disable_seed =") {
				t.Fatalf("saved config must not re-emit deprecated disable_seed:\n%s", text)
			}
			if !strings.Contains(text, "disable_never_auto_seed_patterns") {
				t.Fatalf("saved config missing canonical safety key:\n%s", text)
			}
		})
	}
}

// TestSyncPausedRenameMigration: the renamed database.turso_sync_paused still
// loads, an explicit canonical sync_paused beats it in EITHER direction (a
// stale legacy true must not keep a node off the wire after the operator wrote
// the new key as false), and a Save round trip drops the old spelling while
// keeping the value.
func TestSyncPausedRenameMigration(t *testing.T) {
	cases := []struct {
		name string
		toml string
		want bool
	}{
		{"legacy true migrates", "[database]\nturso_sync_paused = true\n", true},
		{"legacy false migrates", "[database]\nturso_sync_paused = false\n", false},
		{"canonical true loads", "[database]\nsync_paused = true\n", true},
		{"canonical false wins over legacy true", "[database]\nturso_sync_paused = true\nsync_paused = false\n", false},
		{"canonical true wins over legacy false", "[database]\nturso_sync_paused = false\nsync_paused = true\n", true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "config.toml")
			if err := os.WriteFile(path, []byte(tc.toml), 0o600); err != nil {
				t.Fatal(err)
			}
			cfg, logs, err := loadWithLogs(path)
			if err != nil {
				t.Fatal(err)
			}
			if strings.Contains(tc.toml, "turso_sync_paused") && !strings.Contains(logs, "deprecated") {
				t.Errorf("legacy turso_sync_paused warning missing: %q", logs)
			}
			if cfg.Database.SyncPaused != tc.want {
				t.Errorf("sync_paused = %v, want %v", cfg.Database.SyncPaused, tc.want)
			}
			if cfg.Database.DeprecatedTursoSyncPaused != nil {
				t.Error("deprecated turso_sync_paused field must be cleared after load")
			}
			if err := Save(path, cfg); err != nil {
				t.Fatal(err)
			}
			data, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			if strings.Contains(string(data), "turso_sync_paused") {
				t.Fatalf("saved config must not re-emit deprecated turso_sync_paused:\n%s", data)
			}
			again, err := Load(path)
			if err != nil {
				t.Fatal(err)
			}
			if again.Database.SyncPaused != tc.want {
				t.Errorf("after a Save round trip sync_paused = %v, want %v", again.Database.SyncPaused, tc.want)
			}
		})
	}
}

func TestAutoActConfidenceThresholdDefault(t *testing.T) {
	// Omitted key keeps the high-confidence default (85): auto-act only on a
	// >= 85 LLM score, surface everything less confident for confirmation.
	if got := Default().LLM.AutoActConfidenceThreshold; got != 85 {
		t.Fatalf("default threshold = %d, want 85", got)
	}
	path := filepath.Join(t.TempDir(), "config.toml")
	if err := os.WriteFile(path, []byte("[llm]\ntimeout_seconds = 30\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.LLM.AutoActConfidenceThreshold != 85 {
		t.Errorf("omitted key should default to 85, got %d", cfg.LLM.AutoActConfidenceThreshold)
	}
}

func TestAutoActConfidenceThresholdZeroPreserved(t *testing.T) {
	// 0 is meaningful (act on any reported score) and must survive fillZeroes.
	path := filepath.Join(t.TempDir(), "config.toml")
	if err := os.WriteFile(path, []byte("[llm]\nauto_act_confidence_threshold = 0\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.LLM.AutoActConfidenceThreshold != 0 {
		t.Errorf("explicit 0 must be preserved, got %d", cfg.LLM.AutoActConfidenceThreshold)
	}
}

func TestDeprecatedAutoActMigrates(t *testing.T) {
	cases := []struct {
		name string
		toml string
		want int
	}{
		{"true migrates to 0", "[llm]\nauto_act = true\n", 0},
		{"false migrates to 999", "[llm]\nauto_act = false\n", 999},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "config.toml")
			if err := os.WriteFile(path, []byte(tc.toml), 0o600); err != nil {
				t.Fatal(err)
			}
			cfg, err := Load(path)
			if err != nil {
				t.Fatal(err)
			}
			if cfg.LLM.AutoActConfidenceThreshold != tc.want {
				t.Errorf("migrated threshold = %d, want %d", cfg.LLM.AutoActConfidenceThreshold, tc.want)
			}
			if cfg.LLM.DeprecatedAutoAct != nil {
				t.Error("deprecated auto_act must be cleared after migration")
			}
			// Save rewrites the file to the new key, dropping the old one.
			if err := Save(path, cfg); err != nil {
				t.Fatal(err)
			}
			data, _ := os.ReadFile(path)
			if !strings.Contains(string(data), "auto_act_confidence_threshold") {
				t.Errorf("saved config must use the new key:\n%s", data)
			}
			if strings.Contains(string(data), "auto_act =") {
				t.Errorf("saved config must not re-emit the deprecated key:\n%s", data)
			}
		})
	}
}

func TestDeprecatedAutoActYieldsToExplicitNewKey(t *testing.T) {
	// When both keys are present, the explicit new key wins over the old bool —
	// including when it equals the never sentinel 999 (an operator who set it
	// explicitly to "never" must not be flipped to 0 by a stale auto_act=true).
	cases := []struct {
		name string
		toml string
		want int
	}{
		{"explicit 70 wins", "[llm]\nauto_act = true\nauto_act_confidence_threshold = 70\n", 70},
		{"explicit 999 (never) is not clobbered by stale auto_act=true",
			"[llm]\nauto_act = true\nauto_act_confidence_threshold = 999\n", 999},
		{"explicit 0 wins over auto_act=false", "[llm]\nauto_act = false\nauto_act_confidence_threshold = 0\n", 0},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "config.toml")
			if err := os.WriteFile(path, []byte(tc.toml), 0o600); err != nil {
				t.Fatal(err)
			}
			cfg, err := Load(path)
			if err != nil {
				t.Fatal(err)
			}
			if cfg.LLM.AutoActConfidenceThreshold != tc.want {
				t.Errorf("explicit new key should win: got %d, want %d", cfg.LLM.AutoActConfidenceThreshold, tc.want)
			}
		})
	}
}

func TestAutoActConfidenceThresholdNegativeClamped(t *testing.T) {
	// A hand-edited negative threshold is invalid and must not let an
	// unreported (-1) score auto-act: it falls back to the default (85), which
	// still escalates an unreported score since -1 < 85.
	path := filepath.Join(t.TempDir(), "config.toml")
	if err := os.WriteFile(path, []byte("[llm]\nauto_act_confidence_threshold = -5\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.LLM.AutoActConfidenceThreshold != 85 {
		t.Errorf("negative threshold must clamp to the default 85, got %d", cfg.LLM.AutoActConfidenceThreshold)
	}
}

func TestCaptureDelayRuleMatching(t *testing.T) {
	rules := func(rs ...CaptureDelayRule) Config {
		c := Default()
		c.CaptureDelays = rs
		return c
	}
	cases := []struct {
		name  string
		cfg   Config
		agent string
		start bool
		want  time.Duration
	}{
		{"no rules start default", rules(), "claude", true, 10000 * time.Millisecond},
		{"no rules event default", rules(), "claude", false, 2000 * time.Millisecond},
		{"exact match start", rules(CaptureDelayRule{AgentType: "claude", StartMs: 1500, EventMs: 50}), "claude", true, 1500 * time.Millisecond},
		{"exact match event", rules(CaptureDelayRule{AgentType: "claude", StartMs: 1500, EventMs: 50}), "claude", false, 50 * time.Millisecond},
		{"first match wins", rules(
			CaptureDelayRule{AgentType: "claude", StartMs: 100},
			CaptureDelayRule{AgentType: "*", StartMs: 900},
		), "claude", true, 100 * time.Millisecond},
		{"wildcard matches any", rules(CaptureDelayRule{AgentType: "*", StartMs: 300}), "codex", true, 300 * time.Millisecond},
		{"empty agent_type matches any", rules(CaptureDelayRule{AgentType: "", EventMs: 70}), "codex", false, 70 * time.Millisecond},
		{"matched but unset field falls back", rules(CaptureDelayRule{AgentType: "claude", EventMs: 80}), "claude", true, 10000 * time.Millisecond},
		{"non-matching rule skipped", rules(CaptureDelayRule{AgentType: "codex", StartMs: 5}), "claude", true, 10000 * time.Millisecond},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := tc.cfg.CaptureDelay(tc.agent, tc.start); got != tc.want {
				t.Errorf("CaptureDelay(%q, start=%v) = %v, want %v", tc.agent, tc.start, got, tc.want)
			}
		})
	}
}

func TestCaptureDelayLoadedFromTOML(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.toml")
	os.WriteFile(path, []byte("[[capture_delay]]\nagent_type = \"claude\"\nstart_ms = 1500\nevent_ms = 250\n"), 0o600)
	cfg, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if got := cfg.CaptureDelay("claude", true); got != 1500*time.Millisecond {
		t.Errorf("start delay = %v, want 1.5s", got)
	}
	if got := cfg.CaptureDelay("claude", false); got != 250*time.Millisecond {
		t.Errorf("event delay = %v, want 250ms", got)
	}
	// A type without a rule uses the built-in defaults.
	if got := cfg.CaptureDelay("codex", true); got != 10000*time.Millisecond {
		t.Errorf("unmatched start delay = %v, want 10s", got)
	}
}

func TestTaskSourceMatchesAgent(t *testing.T) {
	// MatchesAgent is the single definition of the agent-selector semantics,
	// shared by the daemon's task-source matcher and the frontend's
	// generated-task confirm: id, type, or short name; "" matches any.
	cases := []struct {
		name     string
		selector string
		id, typ  string
		short    string
		want     bool
	}{
		{"empty selector matches any", "", "w1:p1", "claude", "alpha", true},
		{"matches agent id", "w1:p1", "w1:p1", "claude", "alpha", true},
		{"matches agent type", "claude", "w1:p1", "claude", "alpha", true},
		{"matches short name", "alpha", "w1:p1", "claude", "alpha", true},
		{"no match", "beta", "w1:p1", "claude", "alpha", false},
		{"empty short name never matches a named selector", "alpha", "w1:p1", "claude", "", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			src := TaskSource{Agent: tc.selector}
			if got := src.MatchesAgent(tc.id, tc.typ, tc.short); got != tc.want {
				t.Errorf("TaskSource{Agent:%q}.MatchesAgent(%q,%q,%q) = %v, want %v",
					tc.selector, tc.id, tc.typ, tc.short, got, tc.want)
			}
		})
	}
}

// TestSampleConfigParsesWithDocumentedDefaults loads the shipped
// sample/config.toml — the file operators copy — and checks it both parses and
// still describes the real defaults. The sample is documentation that can drift
// silently; this makes a wrong value (or a section that stops parsing) a test
// failure instead of a support question.
func TestSampleConfigParsesWithDocumentedDefaults(t *testing.T) {
	path := filepath.Join("..", "..", "sample", "config.toml")
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read sample config: %v", err)
	}
	cfg, logs, err := loadWithLogs(path)
	if err != nil {
		t.Fatalf("sample config must parse: %v", err)
	}
	if strings.Contains(logs, "deprecated") {
		t.Errorf("sample config uses a deprecated key:\n%s", logs)
	}

	def := Default()
	// Every documented value the sample states outright must be the default it
	// claims to be; the [cli] switch is the one this test was added for.
	if !strings.Contains(string(raw), "ai_agent_friendly_output") {
		t.Error("sample config does not document [cli].ai_agent_friendly_output")
	}
	if !cfg.CLI.AIAgentFriendlyOutput {
		t.Error("sample config must leave the AI-agent footers on")
	}
	if cfg.CLI.AIAgentFriendlyOutput != def.CLI.AIAgentFriendlyOutput {
		t.Errorf("sample [cli].ai_agent_friendly_output = %v, default is %v",
			cfg.CLI.AIAgentFriendlyOutput, def.CLI.AIAgentFriendlyOutput)
	}
	if cfg.ConfidenceThresholds != def.ConfidenceThresholds {
		t.Errorf("sample confidence_thresholds = %+v, defaults are %+v",
			cfg.ConfidenceThresholds, def.ConfidenceThresholds)
	}
	// Compared by VALUE, not with a struct `!=`: the three aging keys are
	// pointers (absent and 0 differ), the sample states them outright and
	// Default leaves them nil, so a struct compare would test addresses. The
	// effective policy is what has to match the defaults the sample documents.
	if cfg.Learning.GraduationN != def.Learning.GraduationN ||
		cfg.Learning.ConfirmationWeight != def.Learning.ConfirmationWeight {
		t.Errorf("sample learning = %+v, defaults are %+v", cfg.Learning, def.Learning)
	}
	for _, key := range []string{"confidence_decay_grace_days", "confidence_decay_days", "stale_rule_removal_days"} {
		if !strings.Contains(string(raw), "\n"+key+" = ") {
			t.Errorf("sample config does not state [learning].%s", key)
		}
	}
	sg, ss, sr := cfg.Learning.ConfidenceDecay()
	if dg, ds, dr := def.Learning.ConfidenceDecay(); sg != dg || ss != ds || sr != dr {
		t.Errorf("sample rule aging = %v/%v/%v, defaults are %v/%v/%v", sg, ss, sr, dg, ds, dr)
	}
	if cfg.Limits != def.Limits {
		t.Errorf("sample limits = %+v, defaults are %+v", cfg.Limits, def.Limits)
	}
	if cfg.TUI.TerminalBell != def.TUI.TerminalBell {
		t.Errorf("sample tui.terminal_bell = %v, default is %v",
			cfg.TUI.TerminalBell, def.TUI.TerminalBell)
	}
	if !strings.Contains(string(raw), "herdr_notification") {
		t.Error("sample config does not document [tui].herdr_notification")
	}
	if cfg.TUI.HerdrNotification != def.TUI.HerdrNotification {
		t.Errorf("sample tui.herdr_notification = %v, default is %v",
			cfg.TUI.HerdrNotification, def.TUI.HerdrNotification)
	}
}

// TestHerdrNotificationDefaultsOnAndCanBeDisabled pins the Load-over-Default
// idiom for a bool that defaults TRUE: an absent key must keep the default,
// and only an explicit false may turn it off.
func TestHerdrNotificationDefaultsOnAndCanBeDisabled(t *testing.T) {
	if !Default().TUI.HerdrNotification {
		t.Fatal("herdr notifications should be on by default")
	}

	dir := t.TempDir()
	tests := []struct {
		name string
		body string
		want bool
	}{
		{"absent key keeps the default", "[tui]\nterminal_bell = true\n", true},
		{"no [tui] table at all", "", true},
		{"explicit false disables", "[tui]\nherdr_notification = false\n", false},
		{"explicit true", "[tui]\nherdr_notification = true\n", true},
	}
	for i, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(dir, fmt.Sprintf("config%d.toml", i))
			if err := os.WriteFile(path, []byte(tc.body), 0o600); err != nil {
				t.Fatal(err)
			}
			cfg, err := Load(path)
			if err != nil {
				t.Fatal(err)
			}
			if cfg.TUI.HerdrNotification != tc.want {
				t.Errorf("HerdrNotification = %v, want %v", cfg.TUI.HerdrNotification, tc.want)
			}
		})
	}
}

func TestLLMCommandEnvRoundTrip(t *testing.T) {
	// Every command carries its own environment; a Save must preserve all of
	// them and must not disturb the scalar keys of the [llm] table (the TOML
	// encoder emits sub-tables after scalars — this pins that).
	path := filepath.Join(t.TempDir(), "config.toml")
	cfg := Default()
	cfg.LLM.Command = []string{"claude", "-p", "hi"}
	cfg.LLM.TimeoutSeconds = 120
	cfg.LLM.EnvFile = "~/.config/hap/llm.env"
	cfg.LLM.Env = map[string]string{"ANTHROPIC_BASE_URL": "https://example.test"}
	cfg.LLM.CommandEnvFile = "/etc/hap/consult.env"
	cfg.LLM.CommandEnv = map[string]string{"ANTHROPIC_MODEL": "opus"}
	cfg.LLM.GenerateTaskEnvFile = "/etc/hap/taskgen.env"
	cfg.LLM.GenerateTaskEnv = map[string]string{"ANTHROPIC_MODEL": "haiku"}
	if err := Save(path, cfg); err != nil {
		t.Fatal(err)
	}
	got, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if got.LLM.TimeoutSeconds != 120 || len(got.LLM.Command) != 3 {
		t.Fatalf("scalar [llm] keys corrupted by the env sub-tables: %+v", got.LLM)
	}
	for _, tc := range []struct {
		name  string
		file  string
		vars  map[string]string
		wantF string
		wantV string
	}{
		{"shared", got.LLM.EnvFile, got.LLM.Env, "~/.config/hap/llm.env", "https://example.test"},
		{"command", got.LLM.CommandEnvFile, got.LLM.CommandEnv, "/etc/hap/consult.env", "opus"},
		{"task_generate", got.LLM.GenerateTaskEnvFile, got.LLM.GenerateTaskEnv, "/etc/hap/taskgen.env", "haiku"},
	} {
		if tc.file != tc.wantF {
			t.Errorf("%s env file = %q, want %q", tc.name, tc.file, tc.wantF)
		}
		if len(tc.vars) != 1 {
			t.Errorf("%s env vars = %v, want one entry", tc.name, tc.vars)
			continue
		}
		for _, v := range tc.vars {
			if v != tc.wantV {
				t.Errorf("%s env value = %q, want %q", tc.name, v, tc.wantV)
			}
		}
	}
}

func TestLLMEnvKeysAbsentByDefault(t *testing.T) {
	// The feature is opt-in: an untouched config gains no env keys on save.
	path := filepath.Join(t.TempDir(), "config.toml")
	if err := Save(path, Default()); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{"env_file", "[llm.env]", "command_env", "task_generate_command_env"} {
		if strings.Contains(string(data), key) {
			t.Errorf("default config emitted %q:\n%s", key, data)
		}
	}
	got, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if summaries := got.LLM.EnvSummaries(); len(summaries) != 0 {
		t.Errorf("summaries = %+v, want none for a default config", summaries)
	}
}

func TestLLMEnvSummariesHideValues(t *testing.T) {
	cfg := Default()
	cfg.LLM.Env = map[string]string{"ANTHROPIC_BASE_URL": "https://example.test"}
	cfg.LLM.CommandEnv = map[string]string{"ZZZ_TOKEN": "s3cret", "AAA_KEY": "s3cret"}
	cfg.LLM.CommandEnvFile = "/etc/hap/consult.env"
	cfg.LLM.LearnFromUserEnvFile = "/etc/hap/learn.env"

	got := cfg.LLM.EnvSummaries()
	if len(got) != 3 {
		t.Fatalf("summaries = %+v, want only the three configured scopes", got)
	}
	if got[0].Scope != "shared" || got[1].Scope != "command" || got[2].Scope != "learn_from_user_command" {
		t.Errorf("scopes = %+v, want them in command order", got)
	}
	if len(got[1].Keys) != 2 || got[1].Keys[0] != "AAA_KEY" || got[1].Keys[1] != "ZZZ_TOKEN" {
		t.Errorf("command keys = %v, want them sorted", got[1].Keys)
	}
	if got[1].File != "/etc/hap/consult.env" {
		t.Errorf("command file = %q, want the configured path", got[1].File)
	}
	if len(got[2].Keys) != 0 {
		t.Errorf("file-only scope reported keys: %v", got[2].Keys)
	}
	// The whole point: no value may appear anywhere in a summary.
	if strings.Contains(fmt.Sprintf("%+v", got), "s3cret") ||
		strings.Contains(fmt.Sprintf("%+v", got), "https://example.test") {
		t.Errorf("summary leaked a value: %+v", got)
	}
}

// Turning chat on reaches out only with a shared database, and then the notice
// names everything that leaves the machine, and how to stop each.
func TestChatEgressNoticeNamesWhatIsSent(t *testing.T) {
	cfg := Default()
	cfg.Chat.Enabled = true
	if got := ChatEgressNotice(cfg); got != "" {
		t.Errorf("a local database: %q", got)
	}
	cfg.Database.Engine, cfg.Database.LibSQLURL = "libsql", "libsql://hap.example.com"
	got := ChatEgressNotice(cfg)
	for _, want := range []string{"network addresses", DefaultChatStunURL, "chat.stun_urls none", "readable text", "7 day(s)",
		"chat.offline_hold_days 0", "chat.enabled false"} {
		if !strings.Contains(got, want) {
			t.Errorf("%q is missing from:\n%s", want, got)
		}
	}
	cfg.Chat.StunURLs, cfg.Chat.OfflineHoldDays = nil, 0
	cfg.Chat.TurnURL, cfg.Chat.TurnUsername, cfg.Chat.TurnPassword = "turn:relay.example.com:3478", "someone", "hunter2"
	got = ChatEgressNotice(cfg)
	if strings.Contains(got, "public address") || strings.Contains(got, "readable text") || strings.Contains(got, "hunter2") ||
		!strings.Contains(got, "turn:relay.example.com:3478") {
		t.Errorf("STUN and holding off, a relay on:\n%s", got)
	}
	cfg.Chat.Enabled = false
	if ChatEgressNotice(cfg) != "" {
		t.Error("chat off still announces something")
	}
}
