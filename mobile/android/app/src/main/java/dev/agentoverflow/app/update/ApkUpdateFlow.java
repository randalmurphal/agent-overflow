package dev.agentoverflow.app.update;

/**
 * The one in-app update this process may have in flight, and every
 * transition it can take.
 *
 * <p>Process-scoped ({@link ApkUpdatePlugin#FLOW}) rather than held by the
 * plugin instance, so a recreated Activity or a reloaded page reads the
 * session Android still has instead of an idle plugin. No Android types:
 * the confirmation is a type parameter ({@code Intent} in the app), so the
 * whole machine is covered on the JVM.
 *
 * <p>Every status is matched by session id. A broadcast for any session but
 * the active one is ignored, so a late failure of an earlier attempt cannot
 * clear a newer one.
 */
final class ApkUpdateFlow<C> {

    enum Phase {
        IDLE("idle"),
        DOWNLOADING("downloading"),
        /** Committed; Android is installing or deciding whether to ask. */
        INSTALLING("installing"),
        /** Android needs the person to confirm, on a screen we hold. */
        CONFIRM("confirm");

        final String wire;

        Phase(String wire) {
            this.wire = wire;
        }
    }

    /** How the last flow ended, for the page's terminal state event. */
    enum Outcome {
        NONE(""),
        FAILED("failed"),
        CANCELED("canceled");

        final String wire;

        Outcome(String wire) {
            this.wire = wire;
        }
    }

    /** One consistent read of the flow. */
    static final class Snapshot {
        final Phase phase;
        final String version;
        final long written;
        final long total;
        final Outcome outcome;
        final String message;

        Snapshot(Phase phase, String version, long written, long total, Outcome outcome, String message) {
            this.phase = phase;
            this.version = version;
            this.written = written;
            this.total = total;
            this.outcome = outcome;
            this.message = message;
        }
    }

    /** Receives every state change, outside the flow's lock. */
    interface Listener {
        void changed(Snapshot snapshot);
    }

    static final int NO_SESSION = -1;

    private Phase phase = Phase.IDLE;
    private String version = "";
    private ApkDownload download;
    private int sessionId = NO_SESSION;
    private C confirmation;
    private long written;
    private long total;
    private Listener listener;

    synchronized void listen(Listener next) {
        listener = next;
    }

    /** Clears the listener only if it is still {@code previous}. */
    synchronized void unlisten(Listener previous) {
        if (listener == previous) {
            listener = null;
        }
    }

    synchronized Snapshot snapshot() {
        return new Snapshot(phase, version, written, total, Outcome.NONE, "");
    }

    synchronized int sessionId() {
        return sessionId;
    }

    synchronized String version() {
        return version;
    }

    synchronized C confirmation() {
        return phase == Phase.CONFIRM ? confirmation : null;
    }

    /** The download in flight, or null. */
    synchronized ApkDownload download() {
        return phase == Phase.DOWNLOADING ? download : null;
    }

    /** Begin a download, owned by {@code owner}. False while anything is in flight. */
    boolean start(String release, ApkDownload owner) {
        Snapshot changed;
        synchronized (this) {
            if (phase != Phase.IDLE) {
                return false;
            }
            phase = Phase.DOWNLOADING;
            version = release;
            download = owner;
            written = 0;
            total = 0;
            changed = snapshot();
        }
        emit(changed);
        return true;
    }

    void progress(ApkDownload owner, long bytes, long size) {
        Snapshot changed;
        synchronized (this) {
            if (download != owner || phase != Phase.DOWNLOADING) {
                return;
            }
            written = bytes;
            total = size;
            changed = snapshot();
        }
        emit(changed);
    }

    /**
     * The download finished and session {@code id} is about to be committed.
     * False when {@code owner} is no longer the active download (cancelled).
     */
    boolean committing(ApkDownload owner, int id) {
        Snapshot changed;
        synchronized (this) {
            if (download != owner || phase != Phase.DOWNLOADING) {
                return false;
            }
            download = null;
            sessionId = id;
            phase = Phase.INSTALLING;
            changed = snapshot();
        }
        emit(changed);
        return true;
    }

    /** The download owned by {@code owner} ended without a commit. */
    void ended(ApkDownload owner, Outcome outcome, String message) {
        synchronized (this) {
            if (download != owner || phase != Phase.DOWNLOADING) {
                return;
            }
        }
        finish(outcome, message);
    }

    /**
     * A status broadcast for session {@code id}. Answers false, changing
     * nothing, when {@code id} is not the active session.
     */
    boolean status(int id, ApkInstallStatus status, C confirm) {
        synchronized (this) {
            if (id == NO_SESSION || id != sessionId || (phase != Phase.INSTALLING && phase != Phase.CONFIRM)) {
                return false;
            }
            if (status.kind == ApkInstallStatus.Kind.CONFIRM && confirm != null) {
                confirmation = confirm;
                phase = Phase.CONFIRM;
            }
        }
        switch (status.kind) {
            case CONFIRM:
                if (confirm == null) {
                    finish(Outcome.FAILED, "Android asked to confirm the update but did not provide the confirmation screen.");
                } else {
                    emit(snapshot());
                }
                return true;
            case SUCCESS:
                finish(Outcome.NONE, "");
                return true;
            case CANCELED:
                finish(Outcome.CANCELED, "");
                return true;
            default:
                finish(Outcome.FAILED, status.message);
                return true;
        }
    }

    /**
     * Session {@code id} no longer exists (the person dismissed Android's
     * screen, or Android cleaned it up). True when that ended the flow.
     */
    boolean sessionGone(int id) {
        return endSession(id, Outcome.CANCELED, "");
    }

    /** End session {@code id} as {@code outcome}. False when it is not the active session. */
    boolean endSession(int id, Outcome outcome, String message) {
        synchronized (this) {
            if (id == NO_SESSION || id != sessionId) {
                return false;
            }
        }
        finish(outcome, message);
        return true;
    }

    /**
     * The person cancelled while Android waits on them. Answers the session
     * to abandon, or {@link #NO_SESSION} when nothing was waiting.
     */
    int cancelConfirmation() {
        int id;
        synchronized (this) {
            if (phase != Phase.CONFIRM) {
                return NO_SESSION;
            }
            id = sessionId;
        }
        finish(Outcome.CANCELED, "");
        return id;
    }

    private void finish(Outcome outcome, String message) {
        Snapshot changed;
        synchronized (this) {
            phase = Phase.IDLE;
            download = null;
            sessionId = NO_SESSION;
            confirmation = null;
            written = 0;
            total = 0;
            changed = new Snapshot(Phase.IDLE, version, 0, 0, outcome, message == null ? "" : message);
            version = "";
        }
        emit(changed);
    }

    private void emit(Snapshot changed) {
        Listener current;
        synchronized (this) {
            current = listener;
        }
        if (current != null) {
            current.changed(changed);
        }
    }
}
