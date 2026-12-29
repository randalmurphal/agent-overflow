package dev.agentoverflow.app.push;

import org.json.JSONException;
import org.json.JSONObject;

/**
 * Pure-JVM notification reducer for Android: maps decrypted E2EE push
 * envelopes to one of three Android notification channels, enforces monotonic
 * per-tag revisions and expiry via {@link TrayStateStore}, drops foreground
 * presentations while never dropping retractions, and delegates rendering to
 * {@link Tray}.
 */
final class TrayNotifier {

    /** High-importance channel for approvals, questions, attention flags, and workflow pauses. */
    static final String CHANNEL_NEEDS_YOU = "ao-needs-you";

    /** Default-importance channel for completed turns. */
    static final String CHANNEL_FINISHED = "ao-finished";

    /** Default-importance channel for errors, sign-out notices, and app updates. */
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
        final String title;
        final String body;
        /** The tap route as an opaque JSON document, forwarded untouched. */
        final String target;

        Presentation(
                String tag,
                String backend,
                String computer,
                String kind,
                String channelId,
                String title,
                String body,
                String target) {
            this.tag = tag;
            this.backend = backend;
            this.computer = computer;
            this.kind = kind;
            this.channelId = channelId;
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

    /** Maps a {@code notify.Kind} wire string to one of the three Android channels. */
    static String channelForKind(String kind) {
        if (kind == null) {
            return CHANNEL_PROBLEMS;
        }
        switch (kind) {
            case "approval-needed":
            case "question-needed":
            case "thread-attention":
            case "workflow-attention":
                return CHANNEL_NEEDS_YOU;
            case "turn-complete":
                return CHANNEL_FINISHED;
            default:
                return CHANNEL_PROBLEMS;
        }
    }

    /**
     * Parses a decrypted E2EE envelope JSON document (matching Go
     * {@code internal/push.Envelope}) into an {@link Action}, or returns
     * {@code null} when malformed or missing an id.
     */
    static Action readEnvelope(String json) {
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
            String tag = tagFor(backend, id);
            long rev = obj.optLong("rev", 0L);
            long exp = obj.optLong("exp", 0L);
            if (obj.optBoolean("retract", false)) {
                return Action.retraction(tag, rev, exp);
            }
            String kind = text(obj.optString("kind", ""));
            String computer = text(obj.optString("computer", ""));
            String title = text(obj.optString("title", ""));
            String body = text(obj.optString("body", ""));
            String target = text(obj.optString("target", ""));
            return Action.presentation(
                    new Presentation(tag, backend, computer, kind, channelForKind(kind), title, body, target),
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

    void apply(Action action, boolean foreground, long nowMs) {
        if (action == null) {
            return;
        }
        if (stateStore != null && !stateStore.accept(action.tag, action.rev, action.retract, action.expiresAt, nowMs)) {
            return;
        }
        if (action.retract) {
            tray.cancel(action.tag);
            return;
        }
        if (foreground) {
            return;
        }
        tray.post(action.presentation);
    }

    private static String text(String value) {
        return value == null ? "" : value.trim();
    }
}
