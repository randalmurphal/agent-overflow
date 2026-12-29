package dev.agentoverflow.app.push;

import android.Manifest;
import android.content.Intent;
import android.os.Build;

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
import java.util.concurrent.ExecutorService;
import java.util.concurrent.Executors;
import java.util.concurrent.atomic.AtomicBoolean;

/**
 * Capacitor plugin bridging Android push enrollment, per-backend grant
 * provisioning/revocation, live-socket retractions, and tap routing.
 *
 * <p>Background alert presentation lives solely in {@link PushMessagingService}
 * (E2EE push); there is no JS {@code present} method.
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
    private static final ExecutorService IO = Executors.newSingleThreadExecutor();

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
        pendingTap = tapFrom(getActivity() == null ? null : getActivity().getIntent());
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
        IO.execute(() -> PushRelayClient.forContext(getContext()).flushPendingRevokes());
    }

    @Override
    protected void handleOnPause() {
        FOREGROUND.set(false);
    }

    @Override
    protected void handleOnNewIntent(Intent intent) {
        JSObject tap = tapFrom(intent);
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
     * Ensures this installation has an active FCM address confirmed with the
     * push relay. On keyless dev builds (no {@code google-services.json}),
     * resolves {@code {configured: false, enrolled: false}}.
     */
    @PluginMethod
    public void ensureEnrolled(PluginCall call) {
        if (FirebaseApp.getApps(getContext()).isEmpty()) {
            JSObject answer = new JSObject();
            answer.put("configured", false);
            answer.put("enrolled", false);
            call.resolve(answer);
            return;
        }
        FirebaseMessaging.getInstance()
                .getToken()
                .addOnCompleteListener(task -> {
                    if (!task.isSuccessful()) {
                        Exception cause = task.getException();
                        call.reject(cause == null ? "no push address" : cause.getMessage());
                        return;
                    }
                    String address = task.getResult();
                    PushMessagingService.rememberAddress(getContext(), address);
                    IO.execute(() -> {
                        try {
                            boolean confirmed = PushRelayClient.forContext(getContext())
                                    .startChallengeIfNeeded("android", address);
                            JSObject answer = new JSObject();
                            answer.put("configured", true);
                            answer.put("enrolled", confirmed);
                            call.resolve(answer);
                        } catch (IOException e) {
                            call.reject(e.getMessage());
                        }
                    });
                });
    }

    /** Provisions (or returns existing) per-backend relay grant + Keystore-wrapped E2EE key. */
    @PluginMethod
    public void provisionGrant(PluginCall call) {
        String backendId = call.getString("backendId", "");
        IO.execute(() -> {
            try {
                PushRelayClient.GrantProvision prov =
                        PushRelayClient.forContext(getContext()).provisionGrant(backendId);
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

    /**
     * Immediately wipes the local grant key, cancels tray notifications for
     * {@code backendId}, clears its revision state, and revokes the grant at
     * the push relay (with offline retry).
     */
    @PluginMethod
    public void revokeGrant(PluginCall call) {
        String backendId = call.getString("backendId", "");
        new AndroidTray(getContext()).cancelForBackend(backendId);
        TrayStateStore.forContext(getContext()).clearBackend(backendId);
        IO.execute(() -> {
            PushRelayClient.forContext(getContext()).revokeGrant(backendId);
            call.resolve();
        });
    }

    /** Withdraws one tray notification by {@code <backend>|<id>} tag (live socket clear). */
    @PluginMethod
    public void retract(PluginCall call) {
        String id = call.getString("id", "");
        if (id == null || id.isEmpty()) {
            call.reject("a retraction needs an id");
            return;
        }
        TrayNotifier notifier = new TrayNotifier(
                new AndroidTray(getContext()),
                TrayStateStore.forContext(getContext()));
        notifier.apply(TrayNotifier.Action.retraction(id, 0L, 0L), false, System.currentTimeMillis());
        call.resolve();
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

    private static JSObject tapFrom(Intent intent) {
        if (intent == null) {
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
