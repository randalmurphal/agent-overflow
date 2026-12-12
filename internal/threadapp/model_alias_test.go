package threadapp

import (
	"errors"
	"testing"

	"agent-overflow/internal/provider"
)

// TestModelInputsRefuseClaudeAliases pins that every model input the service
// stores refuses a Claude alias instead of guessing what it means, and that
// Codex slugs are left for Codex to judge.
func TestModelInputsRefuseClaudeAliases(t *testing.T) {
	service, database, _ := newServiceFixture(t)

	if _, err := service.Create(CreateOptions{ProjectID: "project", Provider: "claude", Model: "opus"}); !errors.Is(err, provider.ErrModelAlias) {
		t.Fatalf("Create(opus) error = %v, want ErrModelAlias", err)
	}
	if threads, err := database.ListThreads(); err != nil || len(threads) != 0 {
		t.Fatalf("threads after a refused create = %d, %v; want none", len(threads), err)
	}

	thread, err := service.Create(CreateOptions{ProjectID: "project", Provider: "claude", Model: "claude-opus-5"})
	if err != nil {
		t.Fatalf("Create(claude-opus-5): %v", err)
	}
	if _, err := service.UpdateModelSelection(thread.ID, "claude", "sonnet[1m]", nil); !errors.Is(err, provider.ErrModelAlias) {
		t.Fatalf("UpdateModelSelection(claude, sonnet[1m]) error = %v, want ErrModelAlias", err)
	}
	if _, err := service.UpdateModelSelection(thread.ID, "claude", "haiku", nil); !errors.Is(err, provider.ErrModelAlias) {
		t.Fatalf("UpdateModelSelection(claude, haiku) error = %v, want ErrModelAlias", err)
	}
	stored, err := database.GetThread(thread.ID)
	if err != nil || stored.Model != "claude-opus-5" {
		t.Fatalf("stored model = %q, %v; want the refused updates to leave claude-opus-5", stored.Model, err)
	}
	updated, err := service.UpdateModelSelection(thread.ID, "claude", "claude-opus-5-5[1m]", nil)
	if err != nil || updated.Thread.Model != "claude-opus-5-5" {
		t.Fatalf("UpdateModelSelection(claude, claude-opus-5-5[1m]) = %q, %v; want claude-opus-5-5", updated.Thread.Model, err)
	}

	service.deps.NewID = func() string { return "codex-thread" }
	codex, err := service.Create(CreateOptions{ProjectID: "project", Provider: "codex", Model: "5.4"})
	if err != nil || codex.Model != "5.4" {
		t.Fatalf("Create(codex, 5.4) = %q, %v; want the slug stored as written", codex.Model, err)
	}
}

func TestValidProviderAndUpdateModelSelectionAcceptsAgy(t *testing.T) {
	if !ValidProvider(string(provider.Agy)) {
		t.Fatal("ValidProvider(agy) = false, want true")
	}
	service, database, _ := newServiceFixture(t)
	thread, err := service.Create(CreateOptions{ProjectID: "project", Provider: "claude", Model: "claude-opus-5"})
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	updated, err := service.UpdateModelSelection(thread.ID, string(provider.Agy), "gemini-4-neon", nil)
	if err != nil {
		t.Fatalf("UpdateModelSelection(agy, gemini-4-neon): %v", err)
	}
	if updated.Thread.Provider != string(provider.Agy) || updated.Thread.Model != "gemini-4-neon" {
		t.Fatalf("updated thread = (%q, %q), want (agy, gemini-4-neon)", updated.Thread.Provider, updated.Thread.Model)
	}
	stored, err := database.GetThread(thread.ID)
	if err != nil || stored.Provider != string(provider.Agy) || stored.Model != "gemini-4-neon" {
		t.Fatalf("stored thread = (%q, %q, err=%v)", stored.Provider, stored.Model, err)
	}
}
