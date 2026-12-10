package treecheck

import (
	"go/ast"
	"go/parser"
	"go/token"
	"strconv"
	"strings"
	"testing"
)

// testSleepBudget freezes existing sleeps per file; lower or remove entries as they disappear.
func testSleepBudgetCheck() goFileCheck {
	budgets := map[string]int{
		"cmd/ao-harness-e2e/main_signal_unix_test.go":               1,
		"cmd/ao-harness-e2e/parentdeath_linux_test.go":              2,
		"cmd/ao-harness-e2e/process_unix_test.go":                   2,
		"cmd/ao-netns/main_linux_test.go":                           1,
		"internal/accountswitch/coordinator_test.go":                1,
		"internal/app/app_boot_trial_test.go":                       1,
		"internal/app/app_fixture_teardown_unix_test.go":            1,
		"internal/app/app_flush_queue_no_session_test.go":           1,
		"internal/app/app_forge_facts_test.go":                      1,
		"internal/app/app_fork_codex_cancel_test.go":                1,
		"internal/app/app_provider_account_usage_test.go":           1,
		"internal/app/app_provider_event_drain_test.go":             1,
		"internal/app/app_ratelimits_test.go":                       1,
		"internal/app/app_remote_watch_loop_test.go":                4,
		"internal/app/app_service_update_test.go":                   1,
		"internal/app/app_session_lifecycle_test.go":                1,
		"internal/app/app_thread_agent_rows_counts_test.go":         1,
		"internal/app/app_thread_agent_rows_peer_test.go":           1,
		"internal/app/app_thread_agent_rows_runs_test.go":           1,
		"internal/app/app_thread_agent_rows_stop_test.go":           1,
		"internal/app/app_thread_announce_test.go":                  1,
		"internal/app/app_thread_tools_boot_sweep_test.go":          1,
		"internal/app/app_thread_tools_reach_owned_test.go":         1,
		"internal/app/app_thread_tools_read_mark_test.go":           3,
		"internal/app/app_thread_transfer_legacy_test.go":           2,
		"internal/app/app_thread_transfer_test.go":                  1,
		"internal/app/app_update_restart_test.go":                   1,
		"internal/app/app_updater_wsl_boot_test.go":                 1,
		"internal/app/app_worker_prompts_remote_test.go":            1,
		"internal/app/app_worktree_removal_test.go":                 1,
		"internal/app/providersmoke_support_test.go":                1,
		"internal/app/providersmoke_worktree_removal_test.go":       3,
		"internal/appupdate/wsl_test.go":                            2,
		"internal/attachedbackends/slow_step_test.go":               3,
		"internal/backendproxy/backendproxy_test.go":                1,
		"internal/backendproxy/slow_step_test.go":                   2,
		"internal/backendproxy/transfer_test.go":                    2,
		"internal/boot/harness_parent_unix_test.go":                 2,
		"internal/boot/serve_supervisor_unix_test.go":               1,
		"internal/boot/update_test.go":                              3,
		"internal/deviceclient/pair_cancel_test.go":                 1,
		"internal/deviceclient/slow_step_test.go":                   3,
		"internal/devscan/enumerate_darwin_test.go":                 1,
		"internal/forgeapi/client_test.go":                          1,
		"internal/forgeapp/ci_actions_test.go":                      1,
		"internal/forgeapp/pr_ci_test.go":                           2,
		"internal/forgeapp/pr_list_test.go":                         2,
		"internal/forgeapp/pr_pump_test.go":                         4,
		"internal/git/forge_write_cancel_test.go":                   2,
		"internal/git/pr_branch_cancel_test.go":                     1,
		"internal/git/scan_clock_test.go":                           1,
		"internal/gitwatch/liveness_test.go":                        1,
		"internal/gitwatch/rebuild_test.go":                         1,
		"internal/harness/replayer_test.go":                         1,
		"internal/harnessclient/launch_test.go":                     2,
		"internal/highlight/release_linux_test.go":                  1,
		"internal/highlight/release_test.go":                        10,
		"internal/highlightapp/live_test.go":                        2,
		"internal/procutil/drain_unix_test.go":                      1,
		"internal/procutil/group_run_test.go":                       1,
		"internal/provider/acp/bg_commands_test.go":                 1,
		"internal/provider/agy/subagent_watch_test.go":              2,
		"internal/provider/claude/rotation_test.go":                 2,
		"internal/provider/claude/session_control_progress_test.go": 2,
		"internal/provider/claude/session_send_test.go":             1,
		"internal/provider/claudetui/session_test.go":               1,
		"internal/provider/codex/async_questions_test.go":           1,
		"internal/provider/codex/child_mailbox_tail_test.go":        1,
		"internal/provider/codex/login_test.go":                     1,
		"internal/provider/codex/reset_credits_test.go":             1,
		"internal/provider/codex/server_requests_test.go":           1,
		"internal/provider/codex/session_close_concurrency_test.go": 3,
		"internal/provider/codex/thread_queue_test.go":              1,
		"internal/provider/process_test.go":                         1,
		"internal/provideraccountapp/usage_resets_admit_test.go":    1,
		"internal/pump/retry_test.go":                               1,
		"internal/remotejobs/runner_test.go":                        1,
		"internal/repotest/android_fixture_unix_test.go":            3,
		"internal/repotest/android_smoke_unix_test.go":              8,
		"internal/repotest/shell_signals_unix_test.go":              1,
		"internal/shellrun/capture_test.go":                         1,
		"internal/shellrun/terminal_test.go":                        3,
		"internal/store/checkpointer_test.go":                       6,
		"internal/supervise/artifact_smoke_unix_test.go":            1,
		"internal/supervise/supervisor_progress_unix_test.go":       1,
		"internal/supervise/trial_unix_test.go":                     1,
		"internal/tailnet/integration_test.go":                      1,
		"internal/terminal/process_test.go":                         1,
		"internal/tracker/jiraprovider/details_test.go":             1,
		"internal/tracker/trackerapi/gate_test.go":                  1,
		"internal/tracker/trackerapi/redirect_test.go":              1,
		"internal/tracker/trackerapi/transfer_test.go":              7,
		"internal/trackerapp/dashboards_test.go":                    1,
		"internal/trackerapp/poker_fake_test.go":                    1,
		"internal/trackerapp/scale_retained_test.go":                1,
		"internal/trackerapp/scale_test.go":                         1,
		"internal/trackerapp/ticket_round_test.go":                  1,
		"internal/transport/attachmentroutes_test.go":               1,
		"internal/transport/authroutes_test.go":                     2,
		"internal/transport/coalesce_test.go":                       1,
		"internal/transport/eventbus_ring_age_test.go":              5,
		"internal/transport/slow_step_test.go":                      2,
		"internal/transport/startup_progress_test.go":               1,
		"internal/transport/trackerroutes_test.go":                  2,
		"internal/triage/background_task_park_test.go":              1,
		"internal/webview2host/download_smoke_rig_windows_test.go":  2,
		"internal/webview2host/find_smoke_windows_test.go":          4,
		"internal/webview2host/focus_smoke_windows_test.go":         1,
		"internal/webview2host/policy_smoke_windows_test.go":        1,
		"internal/webview2host/popup_fakes_windows_test.go":         1,
		"internal/webview2host/popup_lifecycle_windows_test.go":     2,
		"internal/webview2host/popup_smoke_windows_test.go":         2,
		"internal/webview2host/window_watch_smoke_windows_test.go":  1,
		"internal/worktreewatch/manager_test.go":                    1,
		"internal/wsllauncher/update_join_unix_test.go":             3,
	}
	counts := make(map[string]int)
	return goFileCheck{
		name: "TestSleepBudget",
		visit: func(_ *token.FileSet, path string, file *ast.File) {
			if (!strings.HasPrefix(path, "internal/") && !strings.HasPrefix(path, "cmd/")) || !strings.HasSuffix(path, "_test.go") {
				return
			}
			counts[path] = countTestSleeps(file)
		},
		report: func(t *testing.T) {
			for path, count := range counts {
				budget := budgets[path]
				if count > budget {
					t.Errorf("%s: %d time.Sleep calls exceed budget %d", path, count, budget)
				}
				if count < budget {
					t.Errorf("%s: %d time.Sleep calls below budget %d; lower or remove the entry", path, count, budget)
				}
			}
			for path, budget := range budgets {
				if _, ok := counts[path]; !ok {
					t.Errorf("%s: file missing with budget %d; remove the entry", path, budget)
				}
			}
		},
	}
}

func countTestSleeps(file *ast.File) int {
	aliases := make(map[string]bool)
	for _, spec := range file.Imports {
		path, err := strconv.Unquote(spec.Path.Value)
		if err != nil || path != "time" {
			continue
		}
		name := "time"
		if spec.Name != nil {
			name = spec.Name.Name
		}
		if name != "_" && name != "." {
			aliases[name] = true
		}
	}
	count := 0
	ast.Inspect(file, func(node ast.Node) bool {
		call, ok := node.(*ast.CallExpr)
		if !ok {
			return true
		}
		sel, ok := ast.Unparen(call.Fun).(*ast.SelectorExpr)
		if !ok || sel.Sel.Name != "Sleep" {
			return true
		}
		id, ok := ast.Unparen(sel.X).(*ast.Ident)
		if ok && aliases[id.Name] {
			count++
		}
		return true
	})
	return count
}

func TestCountTestSleeps(t *testing.T) {
	const source = `package sample
import clock "time"
func f() {
 (clock.Sleep)(0)
 ((clock).Sleep)(0)
 clock.After(0)
 other.Sleep(0)
}`
	file, err := parser.ParseFile(token.NewFileSet(), "sample_test.go", source, 0)
	if err != nil {
		t.Fatal(err)
	}
	if got := countTestSleeps(file); got != 2 {
		t.Fatalf("countTestSleeps = %d, want 2", got)
	}
}
