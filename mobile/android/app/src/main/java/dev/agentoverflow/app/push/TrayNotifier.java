package dev.agentoverflow.app.push;

import org.json.JSONException;
import org.json.JSONObject;

/**
 * Pure-JVM notification reducer for Android: validates grant-to-backend
 * ownership, maps decrypted E2EE push envelopes onto three Android
 * notification channels, preserves producer-quiet silent flags, and applies
 * revision/expiry gating atomically with tray operations via
 * {@link TrayStateStore}.
 */
final class TrayNotifier {

    static final String CHANNEL_NEEDS_YOU = "ao-needs-you";
    static final String CHANNEL_FINISHED = "ao-finished";
    static final String CHANNEL_PROBLEMS = "ao-problems";

    interface Tray {
        void post(Presentation presentation);

        void cancel(String tag);
    }

    static final class Presentation {
        final String tag;
        final String backend;
        final String computer;
        final String kind;
        final String channelId;
        final boolean silent;
        final String title;
        final String body;
        final String target;

        Presentation(
                String tag,
                String backend,
                String computer,
                String kind,
                String channelId,
                boolean silent,
                String title,
                String body,
                String target) {
            this.tag = tag;
            this.backend = backend;
            this.computer = computer;
            this.kind = kind;
            this.channelId = channelId;
            this.silent = silent;
            this.title = title;
            this.body = body;
            this.target = target;
        }
    }

    static final class Action {
        final boolean retract;
        final String tag;
        final long rev;
        final long expiresAt;
        final Presentation presentation;

        private Action(boolean retract, String tag, long rev, long expiresAt, Presentation presentation) {
            this.retract = retract;
            this.tag = tag;
            this.rev = rev;
            this.expiresAt = expiresAt;
            this.presentation = presentation;
        }

        static Action retraction(String tag, long rev, long expiresAt) {
            return new Action(true, tag, rev, expiresAt, null);
        }

        static Action presentation(Presentation presentation, long rev, long expiresAt) {
            return new Action(false, presentation.tag, rev, expiresAt, presentation);
        }
    }

    static String tagFor(String backend, String id) {
        return backend.isEmpty() ? id : backend + "|" + id;
    }

    static String channelForKind(String kind) {
        if (kind == null) {
            return CHANNEL_PROBLEMS;
        }
        switch (kind) {
            case "approval-needed":
            case "thread-attention":
            case "workflow-attention":
                return CHANNEL_NEEDS_YOU;
            case "turn-complete":
                return CHANNEL_FINISHED;
            default:
                return CHANNEL_PROBLEMS;
        }
    }

    static Action readEnvelope(String json) {
        return readEnvelope(json, "");
    }

    /**
     * Parses a decrypted E2EE envelope JSON document. When
     * {@code expectedBackendId} is non-empty (normal grant-bound push),
     * rejects any envelope claiming a different {@code backend} or
     * {@code target.backendId} so one paired computer cannot forge or retract
     * notifications belonging to another computer.
     */
    static Action readEnvelope(String json, String expectedBackendId) {
        if (json == null || json.isEmpty()) {
            return null;
        }
        try {
            JSONObject obj = new JSONObject(json);
            if (obj.optInt("v", 0) != 1) {
                return null;
            }
            String id = text(obj.optString("id", ""));
            if (id.isEmpty()) {
                return null;
            }
            String backend = text(obj.optString("backend", ""));
            if (expectedBackendId != null && !expectedBackendId.isEmpty() && !expectedBackendId.equals(backend)) {
                return null;
            }
            String tag = tagFor(backend, id);
            long rev = obj.optLong("rev", 0L);
            long exp = obj.optLong("exp", 0L);
            if (obj.optBoolean("retract", false)) {
                return Action.retraction(tag, rev, exp);
            }
            String target = text(obj.optString("target", ""));
            if (expectedBackendId != null && !expectedBackendId.isEmpty() && !target.isEmpty()) {
                JSONObject targetObj = new JSONObject(target);
                String targetBackend = text(targetObj.optString("backendId", ""));
                if (!targetBackend.isEmpty() && !expectedBackendId.equals(targetBackend)) {
                    return null;
                }
            }
            String kind = text(obj.optString("kind", ""));
            String computer = text(obj.optString("computer", ""));
            boolean silent = obj.optBoolean("silent", false);
            String title = text(obj.optString("title", ""));
            String body = text(obj.optString("body", ""));
            return Action.presentation(
                    new Presentation(tag, backend, computer, kind, channelForKind(kind), silent, title, body, target),
                    rev,
                    exp);
        } catch (JSONException e) {
            return null;
        }
    }

    private final Tray tray;
    private final TrayStateStore stateStore;

    TrayNotifier(Tray tray, TrayStateStore stateStore) {
        this.tray = tray;
        this.stateStore = stateStore;
    }

    interface AuthorizationCheck {
        boolean isAuthorized();
    }

    void apply(Action action, boolean foreground, long nowMs) {
        apply(action, foreground, nowMs, null);
    }

    void apply(Action action, boolean foreground, long nowMs, AuthorizationCheck stillAuthorized) {
        if (action == null) {
            return;
        }
        if (stateStore != null) {
            stateStore.applyLocked(tray, action, foreground, nowMs, stillAuthorized);
            return;
        }
        if (stillAuthorized != null && !stillAuthorized.isAuthorized()) {
            return;
        }
        if (action.retract) {
            tray.cancel(action.tag);
        } else if (!foreground) {
            tray.post(action.presentation);
        }
    }

    private static String text(String value) {
        return value == null ? "" : value.trim();
    }
}
