package dev.agentoverflow.app.push;

import android.app.Notification;
import android.app.NotificationChannel;
import android.app.NotificationManager;
import android.app.PendingIntent;
import android.content.Context;
import android.content.Intent;
import android.net.Uri;
import android.service.notification.StatusBarNotification;

import androidx.core.app.NotificationCompat;

import dev.agentoverflow.app.MainActivity;
import dev.agentoverflow.app.R;

/**
 * The Android platform half of {@link TrayNotifier}: creates the three
 * notification channels, builds collision-free tap PendingIntents (keyed by
 * unique data URI rather than 32-bit hash alone), posts, cancels, and clears
 * active notifications for a detached backend.
 */
public final class AndroidTray implements TrayNotifier.Tray {

    static final String EXTRA_TARGET = "dev.agentoverflow.app.push.TARGET";
    static final String EXTRA_ID = "dev.agentoverflow.app.push.ID";

    private final Context context;

    AndroidTray(Context context) {
        this.context = context.getApplicationContext();
    }

    @Override
    public void post(TrayNotifier.Presentation presentation) {
        NotificationManager manager = manager();
        if (manager == null) {
            return;
        }
        ensureChannels(manager);

        Intent tap = new Intent(context, MainActivity.class);
        tap.setFlags(Intent.FLAG_ACTIVITY_NEW_TASK | Intent.FLAG_ACTIVITY_CLEAR_TOP);
        // Unique data URI per full <backend>|<id> tag guarantees distinct
        // PendingIntent identity without relying on 32-bit hashCode alone.
        tap.setData(Uri.parse("ao-notify://tap/" + Uri.encode(presentation.tag)));
        tap.putExtra(EXTRA_TARGET, presentation.target);
        tap.putExtra(EXTRA_ID, presentation.tag);
        PendingIntent pending = PendingIntent.getActivity(
                context,
                0,
                tap,
                PendingIntent.FLAG_UPDATE_CURRENT | PendingIntent.FLAG_IMMUTABLE);

        int priority = TrayNotifier.CHANNEL_NEEDS_YOU.equals(presentation.channelId)
                ? NotificationCompat.PRIORITY_HIGH
                : NotificationCompat.PRIORITY_DEFAULT;

        NotificationCompat.Builder builder = new NotificationCompat.Builder(context, presentation.channelId)
                .setSmallIcon(R.drawable.ic_notification)
                .setContentTitle(presentation.title)
                .setContentText(presentation.body)
                .setContentIntent(pending)
                .setAutoCancel(true)
                .setPriority(priority);
        if (presentation.computer != null && !presentation.computer.isEmpty()) {
            builder.setSubText(presentation.computer);
        }
        if (presentation.backend != null && !presentation.backend.isEmpty()) {
            builder.setGroup("ao:" + presentation.backend);
        }

        Notification notification = builder.build();
        manager.notify(presentation.tag, 0, notification);
    }

    @Override
    public void cancel(String tag) {
        NotificationManager manager = manager();
        if (manager != null) {
            manager.cancel(tag, 0);
        }
    }

    /** Immediately clears every active tray notification belonging to {@code backendId}. */
    void cancelForBackend(String backendId) {
        if (backendId == null || backendId.isEmpty()) {
            return;
        }
        NotificationManager manager = manager();
        if (manager == null) {
            return;
        }
        String prefix = backendId + "|";
        try {
            StatusBarNotification[] active = manager.getActiveNotifications();
            if (active == null) {
                return;
            }
            for (StatusBarNotification sbn : active) {
                String tag = sbn.getTag();
                if (tag != null && tag.startsWith(prefix)) {
                    manager.cancel(tag, sbn.getId());
                }
            }
        } catch (RuntimeException ignored) {
            // Best-effort cleanup if the platform refuses active notification queries.
        }
    }

    private NotificationManager manager() {
        return (NotificationManager) context.getSystemService(Context.NOTIFICATION_SERVICE);
    }

    /**
     * Channel used for notifications posted outside push (e.g.
     * {@code update.PackageReplacedReceiver}).
     */
    public static String channel(NotificationManager manager) {
        ensureChannels(manager);
        return TrayNotifier.CHANNEL_PROBLEMS;
    }

    static void ensureChannels(NotificationManager manager) {
        NotificationChannel needsYou = new NotificationChannel(
                TrayNotifier.CHANNEL_NEEDS_YOU,
                "Needs you",
                NotificationManager.IMPORTANCE_HIGH);
        needsYou.setDescription("Approvals, questions, attention flags, and workflow pauses");
        needsYou.setShowBadge(true);

        NotificationChannel finished = new NotificationChannel(
                TrayNotifier.CHANNEL_FINISHED,
                "Finished",
                NotificationManager.IMPORTANCE_DEFAULT);
        finished.setDescription("Completed agent turns");
        finished.setShowBadge(true);

        NotificationChannel problems = new NotificationChannel(
                TrayNotifier.CHANNEL_PROBLEMS,
                "Problems & updates",
                NotificationManager.IMPORTANCE_DEFAULT);
        problems.setDescription("Errors, sign-out notices, and app updates");
        problems.setShowBadge(true);

        manager.createNotificationChannel(needsYou);
        manager.createNotificationChannel(finished);
        manager.createNotificationChannel(problems);
    }
}
