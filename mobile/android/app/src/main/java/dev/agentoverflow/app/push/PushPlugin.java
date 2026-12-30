package dev.agentoverflow.app.push;

import android.Manifest;
import android.content.Context;
import android.content.Intent;
import android.os.Build;
import android.provider.Settings;

import com.getcapacitor.JSObject;
import com.getcapacitor.PermissionState;
import com.getcapacitor.Plugin;
import com.getcapacitor.PluginCall;
import com.getcapacitor.PluginMethod;
import com.getcapacitor.annotation.CapacitorPlugin;
import com.getcapacitor.annotation.Permission;
import com.getcapacitor.annotation.PermissionCallback;
import com.google.firebase.FirebaseApp;
import com.google.firebase.messaging.FirebaseMessaging;

import java.io.IOException;
import java.security.GeneralSecurityException;
import java.util.concurrent.atomic.AtomicBoolean;

/**
 * Capacitor plugin bridging Android FID push enrollment, per-backend grant
 * provisioning/revocation, live-socket retractions, and authenticated tap
 * routing.
 */
@CapacitorPlugin(
        name = "Push",
        permissions = {
            @Permission(strings = {Manifest.permission.POST_NOTIFICATIONS}, alias = PushPlugin.NOTIFICATIONS)
        })
public class PushPlugin extends Plugin {

    static final String NOTIFICATIONS = "notifications";
    private static final AtomicBoolean FOREGROUND = new AtomicBoolean(false);
    private static volatile PushPlugin live;

    static boolean appIsForeground() {
        return FOREGROUND.get();
    }

    static void notifyEnrollmentChanged() {
        PushPlugin plugin = live;
        if (plugin == null) {
            return;
        }
        plugin.notifyListeners("enrollmentChanged", new JSObject());
    }

    private JSObject pendingTap;

    @Override
    public void load() {
        live = this;
        Context ctx = getContext();
        if (ctx != null) {
            AndroidTray.ensureChannels(ctx);
            AndroidTray.tapSecret(ctx);
        }
        pendingTap = tapFrom(ctx, getActivity() == null ? null : getActivity().getIntent());
    }

    @Override
    protected void handleOnDestroy() {
        if (live == this) {
            live = null;
        }
        FOREGROUND.set(false);
    }

    @Override
    protected void handleOnResume() {
        FOREGROUND.set(true);
        Context appCtx = getContext().getApplicationContext();
        PushMessagingService.RELAY_IO.execute(() -> PushRelayClient.getInstance(appCtx).flushPendingRevokes());
    }

    @Override
    protected void handleOnPause() {
        FOREGROUND.set(false);
    }

    @Override
    protected void handleOnNewIntent(Intent intent) {
        JSObject tap = tapFrom(getContext(), intent);
        if (tap != null) {
            notifyListeners("tap", tap);
        }
    }

    @PluginMethod
    public void requestPermission(PluginCall call) {
        if (Build.VERSION.SDK_INT < Build.VERSION_CODES.TIRAMISU) {
            call.resolve(granted(true));
            return;
        }
        if (getPermissionState(NOTIFICATIONS) == PermissionState.GRANTED) {
            call.resolve(granted(true));
            return;
        }
        requestPermissionForAlias(NOTIFICATIONS, call, "permissionResult");
    }

    @PermissionCallback
    private void permissionResult(PluginCall call) {
        call.resolve(granted(getPermissionState(NOTIFICATIONS) == PermissionState.GRANTED));
    }

    /**
     * Ensures this installation has an active FCM FID confirmed with the push
     * relay. Uses {@code FirebaseMessaging.register()} (required by
     * firebase-messaging 25.1.3 when {@code firebase_messaging_installation_id_enabled=true});
     * the FID arrives via {@link PushMessagingService#onRegistered(String)}
     * and fires {@code enrollmentChanged} once confirmed.
     */
    @PluginMethod
    public void ensureEnrolled(PluginCall call) {
        Context appCtx = getContext().getApplicationContext();
        if (FirebaseApp.getApps(appCtx).isEmpty()) {
            JSObject answer = new JSObject();
            answer.put("configured", false);
            answer.put("enrolled", false);
            call.resolve(answer);
            return;
        }
        boolean force = Boolean.TRUE.equals(call.getBoolean("forceReconfirm", false));
        String fid = PushMessagingService.rememberedFid(appCtx);
        if (fid != null && !fid.isEmpty()) {
            PushMessagingService.RELAY_IO.execute(() -> {
                try {
                    boolean confirmed = PushRelayClient.getInstance(appCtx)
                            .startChallengeIfNeeded("android", fid, System.currentTimeMillis(), force);
                    JSObject answer = new JSObject();
                    answer.put("configured", true);
                    answer.put("enrolled", confirmed);
                    call.resolve(answer);
                } catch (IOException e) {
                    call.reject(e.getMessage());
                }
            });
            return;
        }
        // Trigger FCM FID registration; PushMessagingService.onRegistered will
        // run the relay challenge and emit `enrollmentChanged` once confirmed.
        FirebaseMessaging.getInstance()
                .register()
                .addOnCompleteListener(task -> {
                    if (!task.isSuccessful()) {
                        Exception cause = task.getException();
                        call.reject(cause == null ? "FCM registration failed" : cause.getMessage());
                        return;
                    }
                    JSObject answer = new JSObject();
                    answer.put("configured", true);
                    answer.put("enrolled", false);
                    call.resolve(answer);
                });
    }

    @PluginMethod
    public void capabilities(PluginCall call) {
        JSObject answer = new JSObject();
        answer.put("relayPush", true);
        answer.put("notificationSettings", true);
        answer.put("revisionRetract", true);
        call.resolve(answer);
    }

    @PluginMethod
    public void provisionGrant(PluginCall call) {
        String backendId = call.getString("backendId", "");
        if (backendId == null || backendId.isEmpty()) {
            call.reject("provisionGrant requires a non-empty backendId");
            return;
        }
        Context appCtx = getContext().getApplicationContext();
        PushMessagingService.RELAY_IO.execute(() -> {
            try {
                PushRelayClient.GrantProvision prov = PushRelayClient.getInstance(appCtx)
                        .provisionGrant(backendId, System.currentTimeMillis());
                JSObject answer = new JSObject();
                answer.put("platform", prov.platform);
                answer.put("grantId", prov.grantId);
                answer.put("sendSecret", prov.sendSecret);
                answer.put("encKey", prov.encKeyB64);
                call.resolve(answer);
            } catch (IOException | GeneralSecurityException e) {
                call.reject(e.getMessage());
            }
        });
    }

    @PluginMethod
    public void confirmGrantRegistered(PluginCall call) {
        String backendId = call.getString("backendId", "");
        String grantId = call.getString("grantId", "");
        Context appCtx = getContext().getApplicationContext();
        PushRelayClient relay = PushRelayClient.getInstance(appCtx);
        relay.confirmGrantRegistered(backendId, grantId);
        PushMessagingService.RELAY_IO.execute(relay::flushPendingRevokes);
        call.resolve();
    }

    /**
     * Strict revoke order:
     * 1) Synchronously wipe local grant key + queue relay DELETE (prevents any
     *    concurrent FCM push from decrypting after this call).
     * 2) Atomically cancel active tray entries and clear revision state under
     *    the tray lock.
     * 3) Flush relay DELETE asynchronously on the IO executor.
     */
    @PluginMethod
    public void revokeGrant(PluginCall call) {
        String backendId = call.getString("backendId", "");
        Context appCtx = getContext().getApplicationContext();
        PushRelayClient relay = PushRelayClient.getInstance(appCtx);
        relay.revokeLocalKeyAndQueue(backendId);
        TrayStateStore.getInstance(appCtx).clearBackendLocked(new AndroidTray(appCtx), backendId);
        PushMessagingService.RELAY_IO.execute(relay::flushPendingRevokes);
        call.resolve();
    }

    @PluginMethod
    public void retract(PluginCall call) {
        String id = call.getString("id", "");
        if (id == null || id.isEmpty()) {
            call.reject("a retraction needs an id");
            return;
        }
        long rev = readRev(call);
        Context appCtx = getContext().getApplicationContext();
        TrayNotifier notifier = new TrayNotifier(
                new AndroidTray(appCtx),
                TrayStateStore.getInstance(appCtx));
        notifier.apply(TrayNotifier.Action.retraction(id, rev, 0L), false, System.currentTimeMillis());
        call.resolve();
    }

    /**
     * Reads the monotonic notification revision from Capacitor's JSObject.
     * {@code PluginCall.getLong} returns null for small JSON numbers parsed as
     * {@link Integer} by {@code org.json}, so read through {@code optLong}.
     */
    static long readRev(PluginCall call) {
        if (call == null || call.getData() == null) {
            return 0L;
        }
        long rev = call.getData().optLong("rev", 0L);
        return Math.max(rev, 0L);
    }

    @PluginMethod
    public void openNotificationSettings(PluginCall call) {
        try {
            Context appCtx = getContext().getApplicationContext();
            AndroidTray.ensureChannels(appCtx);
            Intent intent = new Intent(Settings.ACTION_APP_NOTIFICATION_SETTINGS)
                    .putExtra(Settings.EXTRA_APP_PACKAGE, appCtx.getPackageName())
                    .addFlags(Intent.FLAG_ACTIVITY_NEW_TASK);
            appCtx.startActivity(intent);
            call.resolve();
        } catch (RuntimeException e) {
            call.reject("could not open system notification settings", e);
        }
    }

    @PluginMethod
    public void takePendingTap(PluginCall call) {
        JSObject tap = pendingTap;
        pendingTap = null;
        call.resolve(tap == null ? new JSObject() : tap);
    }

    private static JSObject granted(boolean value) {
        JSObject answer = new JSObject();
        answer.put("granted", value);
        return answer;
    }

    /**
     * Validates that the tap intent carries this installation's private tap
     * secret so external apps cannot forge navigation intents to exported
     * {@code MainActivity}.
     */
    private static JSObject tapFrom(Context context, Intent intent) {
        if (context == null || intent == null) {
            return null;
        }
        String suppliedSecret = intent.getStringExtra(AndroidTray.EXTRA_TAP_SECRET);
        if (suppliedSecret == null || !suppliedSecret.equals(AndroidTray.tapSecret(context))) {
            return null;
        }
        String target = intent.getStringExtra(AndroidTray.EXTRA_TARGET);
        if (target == null || target.isEmpty()) {
            return null;
        }
        JSObject tap = new JSObject();
        tap.put("id", intent.getStringExtra(AndroidTray.EXTRA_ID));
        tap.put("target", target);
        return tap;
    }
}
