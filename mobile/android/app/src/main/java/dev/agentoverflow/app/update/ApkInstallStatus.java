package dev.agentoverflow.app.update;

import android.content.pm.PackageInstaller;

/**
 * What one {@code PackageInstaller} status broadcast means for the shell.
 *
 * <p>No Android types beyond the status constants (compile-time ints), so
 * the mapping runs on the JVM. {@link ApkInstallReceiver} acts on it.
 */
final class ApkInstallStatus {

    enum Kind {
        /** Android needs the person to confirm: launch {@code EXTRA_INTENT}. */
        CONFIRM,
        /** Installed. The process is normally gone before this is read. */
        SUCCESS,
        /** The person declined Android's confirmation: not an error. */
        CANCELED,
        /** Refused or failed; {@link #message} is what Android said. */
        FAILURE,
    }

    final Kind kind;
    final String message;

    private ApkInstallStatus(Kind kind, String message) {
        this.kind = kind;
        this.message = message;
    }

    static ApkInstallStatus failure(String message) {
        return new ApkInstallStatus(Kind.FAILURE, message);
    }

    /**
     * Map {@code EXTRA_STATUS} and {@code EXTRA_STATUS_MESSAGE}. Android's
     * own message is kept verbatim; a name stands in only when it sent none.
     */
    static ApkInstallStatus of(int status, String osMessage) {
        if (status == PackageInstaller.STATUS_PENDING_USER_ACTION) {
            return new ApkInstallStatus(Kind.CONFIRM, "");
        }
        if (status == PackageInstaller.STATUS_SUCCESS) {
            return new ApkInstallStatus(Kind.SUCCESS, "");
        }
        if (status == PackageInstaller.STATUS_FAILURE_ABORTED) {
            return new ApkInstallStatus(Kind.CANCELED, "");
        }
        if (osMessage != null && !osMessage.trim().isEmpty()) {
            return failure(osMessage);
        }
        return failure("Android could not install the update (" + name(status) + ").");
    }

    private static String name(int status) {
        switch (status) {
            case PackageInstaller.STATUS_FAILURE_BLOCKED:
                return "blocked";
            case PackageInstaller.STATUS_FAILURE_CONFLICT:
                return "conflicts with the installed app";
            case PackageInstaller.STATUS_FAILURE_INCOMPATIBLE:
                return "incompatible with this device";
            case PackageInstaller.STATUS_FAILURE_INVALID:
                return "invalid APK";
            case PackageInstaller.STATUS_FAILURE_STORAGE:
                return "not enough storage";
            default:
                return "status " + status;
        }
    }
}
