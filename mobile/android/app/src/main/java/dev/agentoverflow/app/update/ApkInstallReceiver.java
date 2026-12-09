package dev.agentoverflow.app.update;

import android.app.PendingIntent;
import android.content.BroadcastReceiver;
import android.content.Context;
import android.content.Intent;
import android.content.pm.PackageInstaller;
import android.util.Log;

import androidx.core.content.IntentCompat;

/**
 * Receives every {@code PackageInstaller} status for a session
 * {@link ApkUpdatePlugin} committed.
 *
 * <p>Not exported: the only sender is the system, through the explicit,
 * package-scoped {@link PendingIntent} built here. A status for any session
 * but the active one is ignored ({@link ApkUpdateFlow#status}).
 *
 * <ul>
 *   <li>{@code STATUS_PENDING_USER_ACTION}: Android needs the person to
 *       confirm (the first self-update, while another app is the installer
 *       of record, or when Android declines to update silently). The
 *       confirmation {@code EXTRA_INTENT} is kept in the flow and launched
 *       only from a resumed Activity: Android blocks a background launch
 *       from here without an error, and dismissing its screen with Home
 *       sends no status. The card offers "Confirm update" until the session
 *       ends.</li>
 *   <li>{@code STATUS_SUCCESS}: nothing to do; the replacement ends this
 *       process and {@link PackageReplacedReceiver} posts the reopen
 *       notification.</li>
 *   <li>{@code STATUS_FAILURE_ABORTED}: the person declined; the flow ends
 *       quietly. Any other failure ends it with Android's message
 *       verbatim. Both disarm the reopen marker for this session.</li>
 * </ul>
 */
public class ApkInstallReceiver extends BroadcastReceiver {

    static PendingIntent statusIntent(Context context, int sessionId) {
        Intent intent = new Intent(context, ApkInstallReceiver.class).setPackage(context.getPackageName());
        // Mutable because PackageInstaller fills in the status extras; the
        // explicit component keeps that safe.
        return PendingIntent.getBroadcast(context, sessionId, intent,
                PendingIntent.FLAG_UPDATE_CURRENT | PendingIntent.FLAG_MUTABLE);
    }

    @Override
    public void onReceive(Context context, Intent intent) {
        int sessionId = intent.getIntExtra(PackageInstaller.EXTRA_SESSION_ID, ApkUpdateFlow.NO_SESSION);
        ApkInstallStatus status = ApkInstallStatus.of(
                intent.getIntExtra(PackageInstaller.EXTRA_STATUS, PackageInstaller.STATUS_FAILURE),
                intent.getStringExtra(PackageInstaller.EXTRA_STATUS_MESSAGE));
        Intent confirmation = status.kind == ApkInstallStatus.Kind.CONFIRM
                ? IntentCompat.getParcelableExtra(intent, Intent.EXTRA_INTENT, Intent.class)
                : null;
        if (!ApkUpdatePlugin.FLOW.status(sessionId, status, confirmation)) {
            return;
        }
        if (ApkUpdatePlugin.FLOW.confirmation() != null) {
            ApkUpdatePlugin.confirmIfResumed();
            return;
        }
        if (status.kind != ApkInstallStatus.Kind.SUCCESS
                && !new ApkUpdateMarker(context.getNoBackupFilesDir()).disarm(sessionId)) {
            Log.w("ApkUpdate", "could not clear the pending update marker");
        }
    }
}
