package boot

import (
	"testing"

	appservice "agent-overflow/internal/app"
	"agent-overflow/internal/harnessrpc"
	"agent-overflow/internal/transport"
)

// TestProductionReceiversRegisterWithoutCollision registers the two real
// receivers (App, Harness) on one dispatcher exactly as bootTransport does.
// Name-based dispatch shares one namespace across receivers, so a future
// App method that shadows a Harness method (or vice versa) must fail here
// at `make go-test` time rather than at `--harness` boot.
func TestProductionReceiversRegisterWithoutCollision(t *testing.T) {
	dispatcher := transport.NewDispatcher()
	if _, err := registerAppMethods(dispatcher, &appservice.App{}, transport.RegisterOptions{
		Package:   "main",
		TypeName:  "App",
		AllowList: transport.NewMethodAllowList(),
	}); err != nil {
		t.Fatalf("register App: %v", err)
	}
	_, err := dispatcher.Register(harnessrpc.New(harnessrpc.Config{}), transport.RegisterOptions{
		Package:   "main",
		TypeName:  "Harness",
		LocalOnly: true,
	})
	if err != nil {
		t.Fatalf("register Harness: %v", err)
	}
}
