package dev.agentoverflow.app.update;

import java.io.File;
import java.io.IOException;
import java.nio.charset.StandardCharsets;
import java.nio.file.Files;

/**
 * Whether the package replacement that just happened was one this app
 * committed.
 *
 * <p>{@code MY_PACKAGE_REPLACED} fires for every replacement, including a
 * developer's {@code adb install -r} and an APK opened from a file manager
 * (whose installer screen already offers "Open"). The "updated, tap to
 * open" notification is for the in-app path only, where committing the
 * session ends the running process with no screen left behind.
 *
 * <p>The plugin arms the marker with the session and release just before
 * it commits, and re-arms it when the person opens Android's confirmation.
 * A failure disarms it only for its own session. The receiver consumes it
 * only while it is fresh ({@link #TTL_MS}) and names the release that is
 * now installed, so an abandoned marker never claims a later manual install.
 */
final class ApkUpdateMarker {

    /** Commit, or the confirmation tap, to replacement. */
    static final long TTL_MS = 10 * 60 * 1000L;

    private final File file;

    ApkUpdateMarker(File dir) {
        this.file = new File(dir, "apk-update-committed");
    }

    void arm(int sessionId, String version, long nowMs) throws IOException {
        Files.write(file.toPath(), (sessionId + "\n" + version + "\n" + nowMs).getBytes(StandardCharsets.UTF_8));
    }

    /**
     * Remove the marker if it belongs to {@code sessionId}, or cannot be read.
     * False only when it should have been removed and could not be.
     */
    boolean disarm(int sessionId) {
        String[] fields = read();
        if (fields != null && !fields[0].equals(Integer.toString(sessionId))) {
            return true;
        }
        return !file.exists() || file.delete();
    }

    /**
     * True exactly once for a marker armed within {@link #TTL_MS} of
     * {@code nowMs} for release {@code installedVersion}. Removes the
     * marker whatever it answers.
     */
    boolean consume(long nowMs, String installedVersion) {
        String[] fields = read();
        if (file.exists() && !file.delete()) {
            return false;
        }
        if (fields == null || !fields[1].equals(installedVersion)) {
            return false;
        }
        try {
            long age = nowMs - Long.parseLong(fields[2]);
            return age >= 0 && age <= TTL_MS;
        } catch (NumberFormatException unreadable) {
            return false;
        }
    }

    /** {sessionId, version, armedAtMs}, or null when absent or unreadable. */
    private String[] read() {
        if (!file.exists()) {
            return null;
        }
        try {
            String[] fields = new String(Files.readAllBytes(file.toPath()), StandardCharsets.UTF_8).split("\n", -1);
            return fields.length == 3 ? fields : null;
        } catch (IOException unreadable) {
            return null;
        }
    }
}
