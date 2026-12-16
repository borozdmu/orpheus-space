package main

import (
	"errors"
	"strings"
	"testing"

	"github.com/orpheus-agents/orpheus-space/internal/config"
)

func TestRunWorkerPrivateEndpointConfiguration(t *testing.T) {
	for _, tc := range []struct {
		name, url, key string
	}{
		{"missing-url", "", "private-secret"},
		{"missing-key", "http://127.0.0.1:19447", ""},
		{"shared-key", "http://127.0.0.1:19447", "core-secret"},
		{"remote", "http://10.0.0.1:19447", "private-secret"},
		{"path", "http://127.0.0.1:19447/api", "private-secret"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("ORPHEUS_PRIVATE_EXECUTION_VERIFIED", "true")
			cfg := config.Config{CoreAPIKey: "core-secret", PrivateWorkerURL: tc.url, PrivateWorkerAPIKey: tc.key}
			err := runWorker(t.Context(), cfg)
			failure, ok := errors.AsType[*commandFailure](err)
			if !ok || failure.phase != "configuration" {
				t.Fatalf("private endpoint not rejected at startup: %v", err)
			}
			if strings.Contains(err.Error(), "private-secret") || strings.Contains(err.Error(), "core-secret") {
				t.Fatal("configuration diagnostic leaked a secret")
			}
		})
	}
	t.Run("disabled-unaffected", func(t *testing.T) {
		t.Setenv("ORPHEUS_PRIVATE_EXECUTION_VERIFIED", "false")
		cfg := config.Config{CoreAPIKey: "core-secret"}
		err := runWorker(t.Context(), cfg)
		failure, ok := errors.AsType[*commandFailure](err)
		if !ok || failure.phase == "configuration" {
			t.Fatalf("legacy worker did not proceed past private configuration: %v", err)
		}
	})
}
