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
		"cmd/ao-harness-e2e/main_signal_unix_test.go":                1,
		"cmd/ao-harness-e2e/parentdeath_linux_test.go":               2,
		"cmd/ao-harness-e2e/process_unix_test.go":                    2,
		"cmd/ao-harness/cmd_lifecycle_test.go":                       1,
		"cmd/ao-mockprovider/engine_test.go":                         4,
		"cmd/ao-mockprovider/session_start_hooks_unix_test.go":       2,
		"cmd/ao-netns/main_linux_test.go":                            2,
		"internal/accountswitch/coordinator_test.go":                 1,
		"internal/acmecert/hook_process_test.go":                     1,
		"internal/app/app_account_probe_test.go":                     1,
		"internal/app/app_agent_guide_spawn_test.go":                 1,
		"internal/app/app_agent_notice_test.go":                      2,
		"internal/app/app_agent_wake_emits_test.go":                  1,
		"internal/app/app_agent_wake_orphan_test.go":                 1,
		"internal/app/app_agy_test.go":                               4,
		"internal/app/app_assistant_handoff_moves_test.go":           1,
		"internal/app/app_assistant_handoff_races_test.go":           5,
		"internal/app/app_assistant_test.go":                         1,
		"internal/app/app_assistants_resume_test.go":                 1,
		"internal/app/app_assistants_switch_test.go":                 2,
		"internal/app/app_background_stop_test.go":                   1,
		"internal/app/app_boot_steps_wait_test.go":                   2,
		"internal/app/app_boot_trial_test.go":                        2,
		"internal/app/app_chat_bar_test.go":                          1,
		"internal/app/app_ci_actions_test.go":                        6,
		"internal/app/app_claude_get_settings_test.go":               1,
		"internal/app/app_codex_developer_instructions_test.go":      2,
		"internal/app/app_codex_provider_queue_test.go":              1,
		"internal/app/app_codex_reconcile_test.go":                   1,
		"internal/app/app_codex_review_test.go":                      2,
		"internal/app/app_codex_thread_cost_test.go":                 3,
		"internal/app/app_command_timeout_test.go":                   1,
		"internal/app/app_composer_integration_test.go":              1,
		"internal/app/app_concurrent_test.go":                        2,
		"internal/app/app_connection_arming_test.go":                 1,
		"internal/app/app_deferred_migrations_test.go":               1,
		"internal/app/app_dictation_test.go":                         1,
		"internal/app/app_draft_transfer_test.go":                    1,
		"internal/app/app_e2e_background_helpers_test.go":            1,
		"internal/app/app_e2e_lifecycle_test.go":                     5,
		"internal/app/app_first_reads_test.go":                       2,
		"internal/app/app_fixture_teardown_unix_test.go":             2,
		"internal/app/app_flush_dispatch_helpers_test.go":            1,
		"internal/app/app_flush_dispatch_join_test.go":               2,
		"internal/app/app_flush_queue_durable_test.go":               1,
		"internal/app/app_flush_queue_integration_test.go":           2,
		"internal/app/app_flush_queue_no_session_test.go":            2,
		"internal/app/app_flush_queue_test.go":                       1,
		"internal/app/app_forge_ci_log_test.go":                      4,
		"internal/app/app_forge_ci_test.go":                          4,
		"internal/app/app_forge_facts_test.go":                       1,
		"internal/app/app_forge_failure_test.go":                     3,
		"internal/app/app_forge_history_test.go":                     1,
		"internal/app/app_forge_merge_test.go":                       4,
		"internal/app/app_forge_review_test.go":                      8,
		"internal/app/app_fork_codex_cancel_test.go":                 2,
		"internal/app/app_fork_load_test.go":                         1,
		"internal/app/app_git_attempts_test.go":                      1,
		"internal/app/app_gitwatch_test.go":                          1,
		"internal/app/app_highlight_diff_seed_test.go":               2,
		"internal/app/app_holder_collection_test.go":                 2,
		"internal/app/app_live_claude_reconcile_test.go":             2,
		"internal/app/app_mcp_codex_status_test.go":                  3,
		"internal/app/app_mcp_live_toggle_test.go":                   3,
		"internal/app/app_mcp_test.go":                               1,
		"internal/app/app_mode_integration_test.go":                  1,
		"internal/app/app_native_network_test.go":                    1,
		"internal/app/app_notifications_desktop_test.go":             3,
		"internal/app/app_own_introduction_caller_test.go":           2,
		"internal/app/app_own_introduction_quit_test.go":             2,
		"internal/app/app_owner_activity_test.go":                    1,
		"internal/app/app_owner_ops_prompts_test.go":                 1,
		"internal/app/app_pending_thread_deletes_test.go":            3,
		"internal/app/app_pr_list_test.go":                           5,
		"internal/app/app_pr_manage_test.go":                         1,
		"internal/app/app_pr_review_submit_test.go":                  4,
		"internal/app/app_project_delete_live_run_test.go":           1,
		"internal/app/app_project_identity_test.go":                  1,
		"internal/app/app_provider_account_sessions_test.go":         2,
		"internal/app/app_provider_account_usage_test.go":            1,
		"internal/app/app_provider_event_drain_test.go":              1,
		"internal/app/app_provider_event_queue_test.go":              2,
		"internal/app/app_provider_orphan_test.go":                   1,
		"internal/app/app_provider_update_group_unix_test.go":        2,
		"internal/app/app_ratelimits_test.go":                        3,
		"internal/app/app_remote_admission_test.go":                  2,
		"internal/app/app_remote_cancel_detach_test.go":              1,
		"internal/app/app_remote_jobs_test.go":                       1,
		"internal/app/app_remote_observation_test.go":                1,
		"internal/app/app_remote_wait_test.go":                       6,
		"internal/app/app_remote_watch_loop_test.go":                 4,
		"internal/app/app_remote_watch_test.go":                      2,
		"internal/app/app_retention_cleanup_test.go":                 1,
		"internal/app/app_review_diff_handles_test.go":               2,
		"internal/app/app_review_diff_records_test.go":               1,
		"internal/app/app_running_work_test.go":                      2,
		"internal/app/app_send_file_attachment_test.go":              1,
		"internal/app/app_send_provider_command_test.go":             1,
		"internal/app/app_service_update_test.go":                    5,
		"internal/app/app_session_lifecycle_test.go":                 3,
		"internal/app/app_session_preinit_teardown_test.go":          1,
		"internal/app/app_session_reaper_test.go":                    1,
		"internal/app/app_session_resumeat_test.go":                  1,
		"internal/app/app_session_runtime_test.go":                   1,
		"internal/app/app_session_stop_lock_test.go":                 10,
		"internal/app/app_settings_test.go":                          1,
		"internal/app/app_shell_command_orphan_test.go":              3,
		"internal/app/app_shell_command_prompt_test.go":              1,
		"internal/app/app_shell_command_test.go":                     5,
		"internal/app/app_shutdown_test.go":                          13,
		"internal/app/app_standing_agent_home_contents_test.go":      2,
		"internal/app/app_start_async_test.go":                       1,
		"internal/app/app_store_maintenance_test.go":                 2,
		"internal/app/app_terminal_job_unix_test.go":                 1,
		"internal/app/app_terminal_test.go":                          1,
		"internal/app/app_test_helpers_test.go":                      1,
		"internal/app/app_text_generation_test.go":                   2,
		"internal/app/app_thread_agent_rows_counts_test.go":          2,
		"internal/app/app_thread_agent_rows_emit_test.go":            2,
		"internal/app/app_thread_agent_rows_peer_open_test.go":       1,
		"internal/app/app_thread_agent_rows_peer_owned_test.go":      1,
		"internal/app/app_thread_agent_rows_peer_test.go":            5,
		"internal/app/app_thread_agent_rows_runs_test.go":            1,
		"internal/app/app_thread_agent_rows_stop_test.go":            1,
		"internal/app/app_thread_agent_rows_worker_lifetime_test.go": 1,
		"internal/app/app_thread_announce_test.go":                   3,
		"internal/app/app_thread_archive_cleanup_test.go":            5,
		"internal/app/app_thread_delete_deliveries_test.go":          1,
		"internal/app/app_thread_delete_gate_test.go":                2,
		"internal/app/app_thread_delete_phases_test.go":              1,
		"internal/app/app_thread_rest_assess_test.go":                1,
		"internal/app/app_thread_rest_binding_test.go":               1,
		"internal/app/app_thread_rest_test.go":                       2,
		"internal/app/app_thread_title_test.go":                      6,
		"internal/app/app_thread_tools_boot_sweep_test.go":           1,
		"internal/app/app_thread_tools_cancel_stop_test.go":          2,
		"internal/app/app_thread_tools_lifecycle_test.go":            1,
		"internal/app/app_thread_tools_mcp_test.go":                  2,
		"internal/app/app_thread_tools_reach_owned_test.go":          1,
		"internal/app/app_thread_tools_read_mark_test.go":            3,
		"internal/app/app_thread_tools_requests_test.go":             3,
		"internal/app/app_thread_transfer_cancel_test.go":            2,
		"internal/app/app_thread_transfer_legacy_test.go":            2,
		"internal/app/app_thread_transfer_test.go":                   3,
		"internal/app/app_tracker_boards_test.go":                    3,
		"internal/app/app_tracker_poker_test.go":                     1,
		"internal/app/app_tracker_ticket_test.go":                    1,
		"internal/app/app_transport_integration_test.go":             1,
		"internal/app/app_turn_allocation_test.go":                   1,
		"internal/app/app_update_restart_test.go":                    4,
		"internal/app/app_updater_wsl_boot_test.go":                  1,
		"internal/app/app_work_admission_test.go":                    1,
		"internal/app/app_worker_prompts_peer_test.go":               1,
		"internal/app/app_worker_prompts_remote_test.go":             2,
		"internal/app/app_workflow_agent_reads_test.go":              2,
		"internal/app/app_workflow_claude_resume_hold_test.go":       2,
		"internal/app/app_workflow_end_sessions_test.go":             2,
		"internal/app/app_workflow_followup_test.go":                 1,
		"internal/app/app_workflow_notifications_test.go":            1,
		"internal/app/app_workflow_provider_test.go":                 1,
		"internal/app/app_workflow_test.go":                          2,
		"internal/app/app_workflow_tool_lifecycle_test.go":           4,
		"internal/app/app_worktree_follow_test.go":                   1,
		"internal/app/app_worktree_merge_cleanup_test.go":            6,
		"internal/app/app_worktree_removal_test.go":                  1,
		"internal/app/app_worktree_setup_test.go":                    1,
		"internal/app/providersmoke_support_test.go":                 1,
		"internal/app/providersmoke_worktree_removal_test.go":        7,
		"internal/app/providersmoke_worktree_test.go":                2,
		"internal/appupdate/wsl_test.go":                             3,
		"internal/attachedbackends/carrier_lookup_test.go":           1,
		"internal/attachedbackends/enrollment_fence_test.go":         2,
		"internal/attachedbackends/slow_step_test.go":                3,
		"internal/backendproxy/backendproxy_test.go":                 1,
		"internal/backendproxy/slow_step_test.go":                    2,
		"internal/backendproxy/transfer_test.go":                     2,
		"internal/cdprelay/endpoint_test.go":                         1,
		"internal/codexmodels/codexmodels_test.go":                   2,
		"internal/codexskills/codexskills_test.go":                   1,
		"internal/codexusage/codexusage_test.go":                     1,
		"internal/contentcache/cache_test.go":                        3,
		"internal/ctxutil/sleep_test.go":                             1,
		"internal/deviceclient/idle_test.go":                         1,
		"internal/deviceclient/keep_renewed_test.go":                 1,
		"internal/deviceclient/pair_cancel_test.go":                  1,
		"internal/deviceclient/renewal_lifetime_test.go":             1,
		"internal/deviceclient/slow_step_test.go":                    3,
		"internal/devscan/enumerate_darwin_test.go":                  1,
		"internal/devscan/scan_linux_test.go":                        1,
		"internal/dictation/live_test.go":                            1,
		"internal/forgeapi/client_test.go":                           2,
		"internal/fswatch/loop_test.go":                              1,
		"internal/git/commit_selection_test.go":                      1,
		"internal/git/fetch_background_test.go":                      1,
		"internal/git/fetch_failure_test.go":                         1,
		"internal/git/fetch_flight_test.go":                          1,
		"internal/git/forge_write_cancel_test.go":                    3,
		"internal/git/gitlab_suggestions_test.go":                    2,
		"internal/git/pr_branch_cancel_test.go":                      2,
		"internal/git/repository_lookup_test.go":                     2,
		"internal/git/scan_clock_test.go":                            2,
		"internal/gitdiff/stream_test.go":                            2,
		"internal/gitwatch/liveness_test.go":                         2,
		"internal/gitwatch/manager_test.go":                          3,
		"internal/gitwatch/rebuild_test.go":                          2,
		"internal/harness/control/control_test.go":                   3,
		"internal/harness/control/server_reap_test.go":               2,
		"internal/harness/forgefake/engine_test.go":                  3,
		"internal/harness/instanceinfo/alive_unix_test.go":           1,
		"internal/harness/instanceinfo/process_unix_test.go":         1,
		"internal/harness/replayer_test.go":                          3,
		"internal/harnessclient/client_test.go":                      4,
		"internal/harnessclient/events_test.go":                      1,
		"internal/harnessclient/group_alive_darwin_test.go":          1,
		"internal/harnessclient/launch_test.go":                      2,
		"internal/harnessrpc/mock_test.go":                           1,
		"internal/harnessrpc/perf_test.go":                           1,
		"internal/harnessrpc/replay_test.go":                         1,
		"internal/harnessrpc/tracker_test.go":                        1,
		"internal/harnessrpc/ui_test.go":                             1,
		"internal/highlight/cache_test.go":                           1,
		"internal/highlight/release_linux_test.go":                   2,
		"internal/highlight/release_test.go":                         10,
		"internal/highlightapp/live_test.go":                         3,
		"internal/identity/passkey_test.go":                          1,
		"internal/keyedlock/keyedlock_test.go":                       2,
		"internal/mcpstatus/cache_test.go":                           3,
		"internal/netisolate/inherit_linux_test.go":                  1,
		"internal/observability/goroutinedump/install_unix_test.go":  3,
		"internal/observability/replay/manager_test.go":              3,
		"internal/observability/replay/writer_test.go":               1,
		"internal/openai/live_test.go":                               1,
		"internal/orphanreaper/reaper_test.go":                       1,
		"internal/pairbootstrap/book_round_test.go":                  1,
		"internal/procutil/drain_test.go":                            1,
		"internal/procutil/drain_unix_test.go":                       1,
		"internal/procutil/group_darwin_test.go":                     2,
		"internal/procutil/group_run_test.go":                        5,
		"internal/provider/acp/bg_commands_test.go":                  1,
		"internal/provider/agy/subagent_watch_test.go":               2,
		"internal/provider/claude/rotation_test.go":                  2,
		"internal/provider/claude/session_control_progress_test.go":  2,
		"internal/provider/claude/session_send_test.go":              1,
		"internal/provider/claudetui/session_test.go":                1,
		"internal/provider/codex/async_questions_test.go":            1,
		"internal/provider/codex/child_mailbox_tail_test.go":         1,
		"internal/provider/codex/login_test.go":                      1,
		"internal/provider/codex/reset_credits_test.go":              1,
		"internal/provider/codex/server_requests_test.go":            1,
		"internal/provider/codex/session_close_concurrency_test.go":  3,
		"internal/provider/codex/thread_queue_test.go":               1,
		"internal/provider/process_test.go":                          1,
		"internal/provideraccountapp/loginsession_test.go":           1,
		"internal/provideraccountapp/restart_recovery_test.go":       1,
		"internal/provideraccountapp/signin_cancel_test.go":          3,
		"internal/provideraccountapp/usage_resets_admit_test.go":     1,
		"internal/provideraccounts/claude_refresh_lock_test.go":      1,
		"internal/providerlifecycleapp/poll_test.go":                 4,
		"internal/providerupdate/notes_test.go":                      2,
		"internal/pump/retry_test.go":                                1,
		"internal/remotejobs/manager_test.go":                        3,
		"internal/remotejobs/runner_test.go":                         2,
		"internal/remotejobs/survivor_test.go":                       1,
		"internal/reviewimage/store_test.go":                         6,
		"internal/selfupdate/stage_unix_test.go":                     2,
		"internal/sessionruntime/connpool_test.go":                   3,
		"internal/shellrun/capture_test.go":                          1,
		"internal/shellrun/service_test.go":                          5,
		"internal/shellrun/terminal_test.go":                         5,
		"internal/store/checkpointer_test.go":                        6,
		"internal/store/convert_test.go":                             1,
		"internal/store/dsn_test.go":                                 2,
		"internal/store/group_commit_test.go":                        2,
		"internal/store/read_snapshot_test.go":                       1,
		"internal/store/thread_delete_holder_test.go":                1,
		"internal/store/tracker_cache_read_slot_test.go":             1,
		"internal/supervise/artifact_smoke_unix_test.go":             2,
		"internal/supervise/supervisor_progress_unix_test.go":        2,
		"internal/supervise/supervisor_recovery_unix_test.go":        1,
		"internal/supervise/supervisor_unix_test.go":                 1,
		"internal/supervise/trial_unix_test.go":                      3,
		"internal/tailnet/integration_test.go":                       1,
		"internal/terminal/manager_test.go":                          4,
		"internal/terminal/process_test.go":                          3,
		"internal/terminal/session_test.go":                          2,
		"internal/testutil/helperproc/helperproc_test.go":            1,
		"internal/textgen/textgen_test.go":                           1,
		"internal/threadapp/service_test.go":                         1,
		"internal/threadtitleapp/service_test.go":                    3,
		"internal/threadtransfer/jobs_test.go":                       1,
		"internal/tracker/jiraprovider/details_test.go":              1,
		"internal/tracker/linear/share_test.go":                      1,
		"internal/tracker/linear/usage_test.go":                      1,
		"internal/tracker/trackerapi/gate_test.go":                   1,
		"internal/tracker/trackerapi/redirect_test.go":               1,
		"internal/tracker/trackerapi/transfer_test.go":               7,
		"internal/trackerapp/dashboards_test.go":                     1,
		"internal/trackerapp/late_observation_fake_test.go":          1,
		"internal/trackerapp/open_ticket_bind_fake_test.go":          1,
		"internal/trackerapp/open_ticket_lifetime_fake_test.go":      2,
		"internal/trackerapp/poker_fake_test.go":                     3,
		"internal/trackerapp/publish_test.go":                        2,
		"internal/trackerapp/pump_board_test.go":                     1,
		"internal/trackerapp/scale_retained_test.go":                 1,
		"internal/trackerapp/scale_test.go":                          1,
		"internal/trackerapp/sync_fake_round_test.go":                1,
		"internal/trackerapp/ticket_round_cross_test.go":             1,
		"internal/trackerapp/ticket_round_helpers_test.go":           1,
		"internal/trackerapp/ticket_round_test.go":                   1,
		"internal/trackerapp/views_behind_test.go":                   1,
		"internal/trackerapp/write_funnel_test.go":                   1,
		"internal/trackerapp/write_lifetime_test.go":                 1,
		"internal/transport/attachmentroutes_test.go":                1,
		"internal/transport/authroutes_test.go":                      3,
		"internal/transport/coalesce_test.go":                        1,
		"internal/transport/conn_presence_test.go":                   1,
		"internal/transport/conn_teardown_test.go":                   4,
		"internal/transport/connsession_test.go":                     2,
		"internal/transport/eventbus_ring_age_test.go":               5,
		"internal/transport/integration_test.go":                     2,
		"internal/transport/mixed_credentials_test.go":               1,
		"internal/transport/server_test.go":                          3,
		"internal/transport/sessionconns_test.go":                    1,
		"internal/transport/shutdown_overrun_test.go":                2,
		"internal/transport/slow_step_test.go":                       4,
		"internal/transport/speechroutes_test.go":                    1,
		"internal/transport/startup_progress_test.go":                2,
		"internal/transport/trackerroutes_test.go":                   3,
		"internal/triage/background_task_park_test.go":               1,
		"internal/webview2host/background_smoke_windows_test.go":     1,
		"internal/webview2host/cdptunnel_test.go":                    1,
		"internal/webview2host/crash_smoke_windows_test.go":          1,
		"internal/webview2host/download_smoke_rig_windows_test.go":   5,
		"internal/webview2host/find_smoke_windows_test.go":           4,
		"internal/webview2host/focus_smoke_windows_test.go":          1,
		"internal/webview2host/policy_smoke_windows_test.go":         2,
		"internal/webview2host/popup_fakes_windows_test.go":          2,
		"internal/webview2host/popup_lifecycle_windows_test.go":      3,
		"internal/webview2host/popup_smoke_windows_test.go":          5,
		"internal/webview2host/process_smoke_windows_test.go":        1,
		"internal/webview2host/window_watch_smoke_windows_test.go":   1,
		"internal/workflow/engine/commands_test.go":                  1,
		"internal/workflow/engine/engine_test.go":                    1,
		"internal/workflowhost/observe_test.go":                      1,
		"internal/workflowhost/start_watchdog_test.go":               1,
		"internal/workflowhost/stop_test.go":                         1,
		"internal/workflowhost/tool_process_test.go":                 5,
		"internal/workspacefiles/integration_test.go":                1,
		"internal/workspacefiles/search_test.go":                     2,
		"internal/worktreesetup/run_process_test.go":                 2,
		"internal/worktreewatch/manager_test.go":                     6,
		"internal/wsllauncher/browserhost_lanes_test.go":             1,
		"internal/wsllauncher/launcher_lifetime_test.go":             1,
		"internal/wsllauncher/launcher_test.go":                      2,
		"internal/wsllauncher/update_join_unix_test.go":              6,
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
