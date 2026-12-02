package git

import (
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"agent-overflow/internal/forgeapi"
	"agent-overflow/internal/testutil"
	"agent-overflow/internal/testutil/mockexec"
)

func TestGHESVersionFloorViewerCanAssignAndCacheLifecycle(t *testing.T) {
	t.Parallel()

	t.Run("version matrix, operation selection and assignee capability", func(t *testing.T) {
		for _, tc := range []struct {
			name            string
			metaBody        string
			metaHeader      http.Header
			viewerPerm      string
			viewerCanAssign bool
			wantOp          string
			wantAssign      bool
			wantErr         string
		}{
			{
				name:     "3.19 refused",
				metaBody: `{"installed_version":"3.19.4"}`,
				wantErr:  "GitHub Enterprise Server on ghes.corp runs 3.19; GitHub Enterprise Server 3.20 or later is needed.",
			},
			{
				name:       "3.20 TRIAGE cannot assign without viewerCanAssign",
				metaBody:   `{"installed_version":"3.20.0"}`,
				viewerPerm: "TRIAGE",
				wantOp:     "PRTickWithoutCanAssign",
				wantAssign: false,
			},
			{
				name:       "3.22 WRITE can assign without viewerCanAssign",
				metaBody:   `{"installed_version":"3.22.5"}`,
				viewerPerm: "WRITE",
				wantOp:     "PRTickWithoutCanAssign",
				wantAssign: true,
			},
			{
				name:            "3.23 honors viewerCanAssign=false even with WRITE",
				metaBody:        `{"installed_version":"3.23.0"}`,
				viewerPerm:      "WRITE",
				viewerCanAssign: false,
				wantOp:          "PRTick",
				wantAssign:      false,
			},
			{
				name:       "header fallback enterprise-server@3.20.3",
				metaBody:   `{}`,
				metaHeader: http.Header{"X-GitHub-Enterprise-Version": {"enterprise-server@3.20.3"}},
				viewerPerm: "WRITE",
				wantOp:     "PRTickWithoutCanAssign",
				wantAssign: true,
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				svc, calls := newForgeAPIService(t, func(call forgeAPICall) forgeAPIAnswer {
					if call.Method == http.MethodGet && call.Path == "meta" {
						return forgeAPIAnswer{Header: tc.metaHeader, Body: tc.metaBody}
					}
					if call.Op == "PRTick" || call.Op == "PRTickWithoutCanAssign" {
						if call.Op == "PRTickWithoutCanAssign" && strings.Contains(call.Query, "viewerCanAssign") {
							t.Errorf("PRTickWithoutCanAssign queried viewerCanAssign")
						}
						pull := githubMergePull(map[string]any{
							"viewerCanUpdate": true, "viewerCanClose": true, "viewerCanReopen": false, "viewerCanLabel": true,
							"reviewRequests": map[string]any{"nodes": []any{}},
							"assignees":      map[string]any{"nodes": []any{}},
							"labels":         map[string]any{"nodes": []any{}},
						})
						if call.Op == "PRTick" {
							pull["viewerCanAssign"] = tc.viewerCanAssign
						}
						return forgeAPIAnswer{Body: githubTickJSON(t, githubMergeRepo(map[string]any{"viewerPermission": tc.viewerPerm}), pull)}
					}
					return forgeAPIAnswer{Status: http.StatusNotFound}
				})
				core := NewCore(WithForgeAPI(svc), WithStaticForgeHosts(map[string]string{"ghes.corp": "github"}))
				ref := PRReference{Forge: "github", Host: "ghes.corp", Namespace: "o", Repo: "r", Number: 7}
				read, err := core.ReadPR(t.Context(), ref, PRReadParts{Detail: true}, nil, nil)
				if tc.wantErr != "" {
					var actionErr *ForgeActionError
					if !errors.As(err, &actionErr) || actionErr.Kind != ForgeErrorRefused || actionErr.Message != tc.wantErr {
						t.Fatalf("ReadPR = %v, want %q", err, tc.wantErr)
					}
					if ops := calls.ops(); len(ops) != 1 || ops[0] != "GET meta" {
						t.Fatalf("refused GHES sent %v, want [GET meta]", ops)
					}
					return
				}
				if err != nil {
					t.Fatalf("ReadPR unexpected error: %v", err)
				}
				if ops := calls.ops(); len(ops) != 2 || ops[0] != "GET meta" || ops[1] != tc.wantOp {
					t.Fatalf("ops = %v, want [GET meta, %s]", ops, tc.wantOp)
				}
				if read.Detail.Manage.Can.Assignees != tc.wantAssign {
					t.Fatalf("Can.Assignees = %v, want %v", read.Detail.Manage.Can.Assignees, tc.wantAssign)
				}
			})
		}
	})

	t.Run("malformed version not cached, TTL expiry and ResetForgeCaches pick up 3.22->3.23 upgrade", func(t *testing.T) {
		var phase atomic.Int32
		svc, calls := newForgeAPIService(t, func(call forgeAPICall) forgeAPIAnswer {
			if call.Method == http.MethodGet && call.Path == "meta" {
				switch phase.Add(1) {
				case 1:
					return forgeAPIAnswer{Body: `{"installed_version":"not-a-version"}`}
				case 2:
					return forgeAPIAnswer{Body: `{"installed_version":"3.22.0"}`}
				default:
					return forgeAPIAnswer{Body: `{"installed_version":"3.23.0"}`}
				}
			}
			pull := githubMergePull(map[string]any{
				"viewerCanUpdate": true, "viewerCanClose": true, "viewerCanReopen": false, "viewerCanLabel": true,
				"reviewRequests": map[string]any{"nodes": []any{}},
				"assignees":      map[string]any{"nodes": []any{}},
				"labels":         map[string]any{"nodes": []any{}},
			})
			if call.Op == "PRTick" {
				pull["viewerCanAssign"] = true
			}
			return forgeAPIAnswer{Body: githubTickJSON(t, githubMergeRepo(nil), pull)}
		})
		now := time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)
		core := NewCore(WithForgeAPI(svc), WithStaticForgeHosts(map[string]string{"ghes.corp": "github"}))
		core.nowFn = func() time.Time { return now }
		ref := PRReference{Forge: "github", Host: "ghes.corp", Namespace: "o", Repo: "r", Number: 7}

		if _, err := core.ReadPR(t.Context(), ref, PRReadParts{Detail: true}, nil, nil); err == nil {
			t.Fatal("malformed version succeeded")
		}
		if _, err := core.ReadPR(t.Context(), ref, PRReadParts{Detail: true}, nil, nil); err != nil {
			t.Fatalf("second attempt (3.22) failed: %v", err)
		}
		// Advance past TTL: re-reads meta -> 3.23 -> selects PRTick.
		now = now.Add(forgeMetaCacheTTL + time.Second)
		if _, err := core.ReadPR(t.Context(), ref, PRReadParts{Detail: true}, nil, nil); err != nil {
			t.Fatalf("post-TTL attempt (3.23) failed: %v", err)
		}
		// ResetForgeCaches also drops cached server version.
		core.ResetForgeCaches()
		if _, err := core.ReadPR(t.Context(), ref, PRReadParts{Detail: true}, nil, nil); err != nil {
			t.Fatalf("post-reset attempt failed: %v", err)
		}
		ops := calls.ops()
		want := "GET meta,GET meta,PRTickWithoutCanAssign,GET meta,PRTick,GET meta,PRTick"
		if got := strings.Join(ops, ","); got != want {
			t.Fatalf("ops = %s, want %s", got, want)
		}
	})

	t.Run("concurrent cold GHES reads coalesce into one GET meta", func(t *testing.T) {
		metaEntered := make(chan struct{}, 2)
		metaRelease := make(chan struct{})
		var metaCount atomic.Int32
		svc, _ := newForgeAPIService(t, func(call forgeAPICall) forgeAPIAnswer {
			if call.Method == http.MethodGet && call.Path == "meta" {
				metaCount.Add(1)
				metaEntered <- struct{}{}
				<-metaRelease
				return forgeAPIAnswer{Body: `{"installed_version":"3.23.0"}`}
			}
			pull := githubMergePull(map[string]any{
				"viewerCanUpdate": true, "viewerCanClose": true, "viewerCanReopen": false, "viewerCanLabel": true, "viewerCanAssign": true,
				"reviewRequests": map[string]any{"nodes": []any{}},
				"assignees":      map[string]any{"nodes": []any{}},
				"labels":         map[string]any{"nodes": []any{}},
			})
			return forgeAPIAnswer{Body: githubTickJSON(t, githubMergeRepo(nil), pull)}
		})
		core := NewCore(WithForgeAPI(svc), WithStaticForgeHosts(map[string]string{"ghes.corp": "github"}))
		ref := PRReference{Forge: "github", Host: "ghes.corp", Namespace: "o", Repo: "r", Number: 7}

		var wg sync.WaitGroup
		errs := make([]error, 2)
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, errs[0] = core.ReadPR(t.Context(), ref, PRReadParts{Detail: true}, nil, nil)
		}()
		<-metaEntered
		// Launch the second caller while GET meta is guaranteed in flight.
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, errs[1] = core.ReadPR(t.Context(), ref, PRReadParts{Detail: true}, nil, nil)
		}()
		close(metaRelease)
		wg.Wait()
		for i, err := range errs {
			if err != nil {
				t.Fatalf("goroutine %d: %v", i, err)
			}
		}
		if got := metaCount.Load(); got != 1 {
			t.Fatalf("concurrent cold GHES reads sent %d GET meta calls, want 1", got)
		}
	})

	t.Run("cloud hosts (github.com and *.ghe.com) make zero GET meta calls", func(t *testing.T) {
		for _, host := range []string{"github.com", "acme.ghe.com"} {
			t.Run(host, func(t *testing.T) {
				svc, calls := newForgeAPIService(t, func(call forgeAPICall) forgeAPIAnswer {
					if call.Op == "PRTick" {
						pull := githubMergePull(map[string]any{
							"viewerCanUpdate": true, "viewerCanClose": true, "viewerCanReopen": false, "viewerCanLabel": true, "viewerCanAssign": true,
							"reviewRequests": map[string]any{"nodes": []any{}},
							"assignees":      map[string]any{"nodes": []any{}},
							"labels":         map[string]any{"nodes": []any{}},
						})
						return forgeAPIAnswer{Body: githubTickJSON(t, githubMergeRepo(nil), pull)}
					}
					return forgeAPIAnswer{Status: http.StatusNotFound}
				})
				core := NewCore(WithForgeAPI(svc))
				ref := PRReference{Forge: "github", Host: host, Namespace: "o", Repo: "r", Number: 7}
				if _, err := core.ReadPR(t.Context(), ref, PRReadParts{Detail: true}, nil, nil); err != nil {
					t.Fatalf("ReadPR(%s) = %v", host, err)
				}
				if ops := calls.ops(); len(ops) != 1 || ops[0] != "PRTick" {
					t.Fatalf("cloud host %s ops = %v, want [PRTick]", host, ops)
				}
			})
		}
	})
}

func TestGHESFloorEnforcedOnWriteCreatePRAndResolveRepository(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("PATH trap uses a POSIX shell script")
	}
	// Put a trap gh binary first on PATH that records any invocation.
	binDir := t.TempDir()
	marker := filepath.Join(t.TempDir(), "gh-ran")
	mockexec.Write(t, filepath.Join(binDir, "gh"), "#!/bin/sh\ntouch '"+marker+"'\necho 'https://ghes319.corp/o/r/pull/1'\n")
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("GH_REPO", "")
	t.Setenv("GH_HOST", "")

	ghConfigDir := t.TempDir()
	writeTestConfigFile(t, filepath.Join(ghConfigDir, "hosts.yml"), "ghes319.corp:\n  oauth_token: tok\n", 0o600)

	var metaHosts []string
	var metaMu sync.Mutex
	svc, calls := newForgeAPIService(t, func(call forgeAPICall) forgeAPIAnswer {
		if call.Method == http.MethodGet && call.Path == "meta" {
			metaMu.Lock()
			metaHosts = append(metaHosts, call.Host)
			metaMu.Unlock()
			return forgeAPIAnswer{Body: `{"installed_version":"3.19.1"}`}
		}
		return forgeAPIAnswer{Status: http.StatusInternalServerError}
	})
	core := NewCore(
		WithForgeAPI(svc),
		withCLIForgeHostsEnv(testCLIEnv(t, "linux", t.TempDir(), map[string]string{"GH_CONFIG_DIR": ghConfigDir})),
	)

	// 1. HTTP write refusal retains NotSentError.
	ref := PRReference{Forge: "github", Host: "ghes319.corp", Namespace: "o", Repo: "r", Number: 1}
	_, err := core.PostPRComment(t.Context(), ref, "hello")
	var actionErr *ForgeActionError
	if !forgeapi.WriteNotApplied(err) || !errors.As(err, &actionErr) || !strings.Contains(actionErr.Message, "3.20") {
		t.Fatalf("PostPRComment on 3.19 = %v, want NotSent floor refusal", err)
	}

	// 2. ResolveRepository enforces the GHES floor as a non-retryable failure (no GET repos/o/r).
	ghesRepo := initGitRepo(t)
	testutil.RunGit(t, ghesRepo, "remote", "add", "origin", "https://ghes319.corp/o/r.git")
	res := core.ResolveRepository(t.Context(), ghesRepo, RepoIdentity{Repository: true, RemoteURL: "https://ghes319.corp/o/r.git"})
	if res.RepositoryID != "" || res.LookupRetryable || !strings.Contains(res.LookupError, "3.20") {
		t.Fatalf("ResolveRepository on 3.19 = %+v, want non-retryable floor refusal", res)
	}

	// 3. CreatePR preflights GH_REPO (HOST/O/R, O/R + GH_HOST, O/R + sole GHES login) and remote.*.gh-resolved.
	cloudRepo := initGitRepo(t)
	testutil.RunGit(t, cloudRepo, "remote", "add", "origin", "https://github.com/o/r.git")

	for _, tc := range []struct {
		name   string
		cwd    string
		ghRepo string
		ghHost string
	}{
		{"origin on 3.19", ghesRepo, "", ""},
		{"GH_REPO host/o/r overrides cloud origin", cloudRepo, "ghes319.corp/o/r", ""},
		{"GH_REPO o/r with GH_HOST overrides cloud origin", cloudRepo, "o/r", "ghes319.corp"},
		{"GH_REPO o/r with sole GHES login in hosts.yml", cloudRepo, "o/r", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("GH_REPO", tc.ghRepo)
			t.Setenv("GH_HOST", tc.ghHost)
			_, createErr := core.CreatePR(t.Context(), tc.cwd, "Fix", "Body", "", false)
			if !forgeapi.WriteNotApplied(createErr) || !errors.As(createErr, &actionErr) || !strings.Contains(actionErr.Message, "3.20") {
				t.Fatalf("CreatePR(%s) = %v, want NotSent floor refusal", tc.name, createErr)
			}
		})
	}

	// Default remote configured via `gh repo set-default` (`remote.upstream.gh-resolved = base`)
	// overrides cloud origin as well.
	forkRepo := initGitRepo(t)
	testutil.RunGit(t, forkRepo, "remote", "add", "origin", "https://github.com/fork/r.git")
	testutil.RunGit(t, forkRepo, "remote", "add", "upstream", "https://ghes319.corp/o/r.git")
	testutil.RunGit(t, forkRepo, "config", "remote.upstream.gh-resolved", "base")
	if _, createErr := core.CreatePR(t.Context(), forkRepo, "Fix", "Body", "", false); !forgeapi.WriteNotApplied(createErr) || !errors.As(createErr, &actionErr) || !strings.Contains(actionErr.Message, "3.20") {
		t.Fatalf("CreatePR with gh-resolved upstream = %v, want NotSent floor refusal", createErr)
	}

	if _, statErr := os.Stat(marker); statErr == nil {
		t.Fatal("trap gh binary was executed despite GHES 3.19 preflight refusal")
	}
	if ops := calls.ops(); len(ops) != 1 || ops[0] != "GET meta" {
		t.Fatalf("calls = %v, want single cached GET meta", ops)
	}
}

func TestGitHubCoAuthorOnlyEmitsVerifiedGitHubComTrailer(t *testing.T) {
	t.Parallel()
	author := &struct {
		Login      string `json:"login"`
		DatabaseID int64  `json:"databaseId"`
		Name       string `json:"name"`
	}{Login: "octo", DatabaseID: 42, Name: "Octo Cat"}
	for _, tc := range []struct {
		host string
		want string
	}{
		{"github.com", "Co-authored-by: Octo Cat <42+octo@users.noreply.github.com>"},
		{"acme.ghe.com", ""},
		{"github.acme.corp", ""},
		{"github.acme.corp:8443", ""},
	} {
		if got := githubCoAuthor(author, "alice", tc.host); got != tc.want {
			t.Errorf("githubCoAuthor(host=%q) = %q, want %q", tc.host, got, tc.want)
		}
	}
}
