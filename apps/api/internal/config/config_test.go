package config

import (
	"testing"
	"time"
)

func TestLoadUsesConfigurableImageLimit(t *testing.T) {
	t.Setenv("MAX_IMAGE_BYTES", "4194304")
	t.Setenv("APP_ENV", "production")

	configuration, err := Load()
	if err != nil {
		t.Fatal(err)
	}

	if configuration.MaxImageBytes != 4*1024*1024 {
		t.Fatalf("expected 4 MiB, got %d", configuration.MaxImageBytes)
	}
	if len(configuration.AllowedOrigins) != 2 {
		t.Fatalf("expected production origins only, got %v", configuration.AllowedOrigins)
	}
}

func TestBeaconSystemIsOptional(t *testing.T) {
	configuration, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	if configuration.BeaconSystemAddress != "" || configuration.BeaconKeeper {
		t.Fatalf("unexpected default Beacon config: %+v", configuration)
	}
}

func TestBeaconSystemRequiresRPC(t *testing.T) {
	t.Setenv("BEACON_SYSTEM_ADDRESS", "0xbeac0")
	t.Setenv("STARKNET_RPC_URL", "")
	if _, err := Load(); err == nil {
		t.Fatal("accepted a Beacon system without RPC")
	}
	t.Setenv("STARKNET_RPC_URL", "http://127.0.0.1:5050")
	configuration, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	if configuration.BeaconSystemAddress != "0xbeac0" {
		t.Fatalf("unexpected Beacon system %q", configuration.BeaconSystemAddress)
	}
}

func TestBeaconKeeperRequiresSignerAndSystem(t *testing.T) {
	for _, name := range []string{"SUPPLY_DROP_KEEPER_PRIVATE_KEY", "BEACON_SYSTEM_ADDRESS"} {
		t.Run(name, func(t *testing.T) {
			beaconKeeperEnvironment(t)
			t.Setenv(name, "")
			if _, err := Load(); err == nil {
				t.Fatalf("enabled Beacon keeper without %s", name)
			}
		})
	}
	beaconKeeperEnvironment(t)
	configuration, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	if !configuration.BeaconKeeper {
		t.Fatal("expected Beacon keeper")
	}
}

func beaconKeeperEnvironment(t *testing.T) {
	t.Helper()
	t.Setenv("SUPPLY_DROP_SYSTEM_ADDRESS", "0x123")
	t.Setenv("SUPPLY_DROP_KEEPER_ACCOUNT_ADDRESS", "0x456")
	t.Setenv("SUPPLY_DROP_KEEPER_PRIVATE_KEY", "0x789")
	t.Setenv("STARKNET_RPC_URL", "http://127.0.0.1:5050")
	t.Setenv("BEACON_SYSTEM_ADDRESS", "0xbeac0")
	t.Setenv("BEACON_KEEPER_ENABLED", "true")
}

func TestSurvivorPayoutsWithoutSupplyDrop(t *testing.T) {
	t.Setenv("SURVIVOR_PAYOUTS_ENABLED", "true")
	t.Setenv("SUPPLY_DROP_SYSTEM_ADDRESS", "")
	t.Setenv("SUPPLY_DROP_KEEPER_ACCOUNT_ADDRESS", "0x456")
	t.Setenv("SUPPLY_DROP_KEEPER_PRIVATE_KEY", "0x789")
	t.Setenv("STARKNET_RPC_URL", "http://127.0.0.1:5050")
	cfg, err := Load()
	if err != nil || !cfg.SurvivorPayouts || cfg.SupplyDropKeeperEnabled() {
		t.Fatalf("payout-only configuration: %v", err)
	}
	for _, key := range []string{"STARKNET_RPC_URL", "SUPPLY_DROP_KEEPER_ACCOUNT_ADDRESS", "SUPPLY_DROP_KEEPER_PRIVATE_KEY"} {
		t.Run(key, func(t *testing.T) {
			t.Setenv(key, "")
			if _, err := Load(); err == nil {
				t.Fatal("incomplete payout signer accepted")
			}
		})
	}
}

func TestLoadConfiguresSupplyDropKeeper(t *testing.T) {
	t.Setenv("SUPPLY_DROP_SYSTEM_ADDRESS", "0x123")
	t.Setenv("SUPPLY_DROP_KEEPER_ACCOUNT_ADDRESS", "0x456")
	t.Setenv("SUPPLY_DROP_KEEPER_PRIVATE_KEY", "0x789")

	configuration, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	if !configuration.SupplyDropKeeperEnabled() {
		t.Fatalf("unexpected supply_drop keeper config")
	}
}

func TestLoadRejectsPartialSupplyDropKeeper(t *testing.T) {
	t.Setenv("SUPPLY_DROP_SYSTEM_ADDRESS", "0x123")
	if _, err := Load(); err == nil {
		t.Fatal("expected partial supply_drop keeper config to fail")
	}
}

func TestLoadRejectsInvalidImageLimit(t *testing.T) {
	t.Setenv("MAX_IMAGE_BYTES", "0")

	if _, err := Load(); err == nil {
		t.Fatal("expected invalid image limit to fail")
	}
}

func TestLoadParsesAllowedOrigins(t *testing.T) {
	t.Setenv("ALLOWED_ORIGINS", "https://one.example, https://two.example")

	configuration, err := Load()
	if err != nil {
		t.Fatal(err)
	}

	if got := len(configuration.AllowedOrigins); got != 2 {
		t.Fatalf("expected 2 origins, got %d", got)
	}
}

func TestLoadValidatesToriiURL(t *testing.T) {
	t.Setenv("TORII_URL", "http://127.0.0.1:8081")

	configuration, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	if configuration.ToriiURL != "http://127.0.0.1:8081" {
		t.Fatalf("unexpected Torii URL %q", configuration.ToriiURL)
	}

	t.Setenv("TORII_URL", "file:///data/torii")
	if _, err := Load(); err == nil {
		t.Fatal("expected non-HTTP Torii URL to fail")
	}
}

func TestLoadRequiresCompleteImageStorageConfiguration(t *testing.T) {
	t.Setenv("IMAGE_BUCKET", "stakewars-art")
	if _, err := Load(); err == nil {
		t.Fatal("expected partial image storage configuration to fail")
	}

	t.Setenv("IMAGE_PUBLIC_URL", "https://assets.stakewars.gg")
	t.Setenv("S3_ENDPOINT", "https://fly.storage.tigris.dev")
	t.Setenv("AWS_ACCESS_KEY_ID", "test-key")
	t.Setenv("AWS_SECRET_ACCESS_KEY", "test-secret")
	configuration, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	if !configuration.ImageStorageEnabled() {
		t.Fatal("expected image storage to be enabled")
	}
}

func TestSurvivorFinalPrizeDeadline(t *testing.T) {
	t.Setenv("SURVIVOR_FINAL_PRIZE_DEADLINE", "2026-12-21T03:00:00Z")
	cfg, err := Load()
	if err != nil || !cfg.SurvivorFinalPrizeDeadline.Equal(time.Date(2026, 12, 21, 3, 0, 0, 0, time.UTC)) {
		t.Fatalf("final prize deadline = %v, %v", cfg.SurvivorFinalPrizeDeadline, err)
	}
	t.Setenv("SURVIVOR_FINAL_PRIZE_DEADLINE", "Dec 21")
	if _, err = Load(); err == nil {
		t.Fatal("an unparseable final prize deadline should be refused")
	}
}
