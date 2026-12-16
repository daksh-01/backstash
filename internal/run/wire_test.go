package run

import (
	"slices"
	"testing"

	"backstash/internal/config"
)

func TestSecretPathsPerProvider(testState *testing.T) {
	app := &config.App{SecretsPath: "ns/backup"}
	for provider, want := range map[string][]string{
		"":                        {"/backstash/shared", "ns/backup"},
		config.ProviderAWS:        {"/backstash/shared", "ns/backup"},
		config.ProviderEnv:        {"env"},
		config.ProviderKubernetes: {"", "ns/backup"}, // no default shared Secret
	} {
		cfg := &config.Config{Host: config.Host{SecretsProvider: provider}}
		if got := SecretPaths(cfg, app); !slices.Equal(got, want) {
			testState.Errorf("%q: got %v, want %v", provider, got, want)
		}
	}
}
