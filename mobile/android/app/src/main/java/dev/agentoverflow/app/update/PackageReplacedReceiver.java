package dev.agentoverflow.app.update;

import android.app.Notification;
import android.app.NotificationManager;
import android.app.PendingIntent;
import android.content.BroadcastReceiver;
import android.content.Context;
import android.content.Intent;
import android.util.Log;

import androidx.core.app.NotificationCompat;

import java.io.IOException;

import dev.agentoverflow.app.MainActivity;
import dev.agentoverflow.app.R;
import dev.agentoverflow.app.push.AndroidTray;

/**
 * Committing an in-app update replaces the package, which ends the running
 * process and leaves the person on the launcher with nothing to say why.
 * {@code MY_PACKAGE_REPLACED} is delivered to the NEW build once it is
 * installed; this posts one tap-to-open notification on the shell's
 * channel, but only for a fresh replacement this app committed with the
 * release now installed ({@link ApkUpdateMarker}).
 */
public class PackageReplacedReceiver extends BroadcastReceiver {

    /** The tray tag; the plugin cancels it once the app is open again. */
    static final String TAG = "dev.agentoverflow.app.update.UPDATED";

    @Override
    public void onReceive(Context context, Intent intent) {
        if (!Intent.ACTION_MY_PACKAGE_REPLACED.equals(intent.getAction())) {
            return;
        }
        try {
            new ApkCache(context.getCacheDir()).clear();
        } catch (IOException failure) {
            Log.w("ApkUpdate", "could not clear the installed APK", failure);
        }
        ApkUpdateMarker marker = new ApkUpdateMarker(context.getNoBackupFilesDir());
        if (!marker.consume(System.currentTimeMillis(), ApkUpdatePlugin.versionName(context))) {
            return;
        }
        NotificationManager manager = (NotificationManager) context.getSystemService(Context.NOTIFICATION_SERVICE);
        if (manager == null) {
            return;
        }
        Intent open = new Intent(context, MainActivity.class)
                .setFlags(Intent.FLAG_ACTIVITY_NEW_TASK | Intent.FLAG_ACTIVITY_CLEAR_TOP);
        PendingIntent tap = PendingIntent.getActivity(context, TAG.hashCode(), open,
                PendingIntent.FLAG_UPDATE_CURRENT | PendingIntent.FLAG_IMMUTABLE);
        Notification notification = new NotificationCompat.Builder(context, AndroidTray.channel(manager))
                .setSmallIcon(R.drawable.ic_notification)
                .setContentTitle("Agent Overflow updated")
                .setContentText("Tap to open")
                .setContentIntent(tap)
                .setAutoCancel(true)
                .setPriority(NotificationCompat.PRIORITY_DEFAULT)
                .build();
        manager.notify(TAG, 0, notification);
    }
}
