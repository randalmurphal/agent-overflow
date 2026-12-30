package dev.agentoverflow.app.push;

import android.content.Context;
import android.content.SharedPreferences;
import android.util.Log;

import androidx.annotation.NonNull;

import com.google.firebase.messaging.FirebaseMessagingService;
import com.google.firebase.messaging.RemoteMessage;

import java.io.IOException;
import java.util.Map;
import java.util.concurrent.ExecutorService;
import java.util.concurrent.Executors;

/**
 * Receives FCM FID lifecycle callbacks and data-only messages on Android:
 * <ol>
 *   <li>{@link #onRegistered(String)} receives the Firebase Installation ID (FID)
 *       when {@code firebase_messaging_installation_id_enabled=true} and initiates
 *       relay enrollment/rotation on a background executor.</li>
 *   <li>{@link #onMessageReceived(RemoteMessage)} handles silent relay verification
 *       nonces ({@code type=verify}) and E2EE notification envelopes ({@code v=1, gid, ct}).</li>
 * </ol>
 */
public class PushMessagingService extends FirebaseMessagingService {

    private static final String TAG = "AOPush";
    static final String PREFS = "dev.agentoverflow.app.push";
    static final String KEY_FID = "fid";

    /** Shared background executor so network calls never block FCM's short callback window. */
    static final ExecutorService RELAY_IO = Executors.newSingleThreadExecutor();

    @Override
    public void onMessageReceived(@NonNull RemoteMessage message) {
        Map<String, String> data = message.getData();
        if (data == null || data.isEmpty()) {
            return;
        }
        final Context appCtx = getApplicationContext();
        final PushRelayClient relay = PushRelayClient.getInstance(appCtx);

        if ("verify".equals(data.get("type"))) {
            final String requestId = data.get("rid");
            final String nonce = data.get("n");
            RELAY_IO.execute(() -> {
                try {
                    if (relay.handleVerificationPush(requestId, nonce, System.currentTimeMillis())) {
                        PushPlugin.notifyEnrollmentChanged();
                    }
                } catch (IOException e) {
                    Log.w(TAG, "push verification confirmation failed", e);
                }
            });
            return;
        }

        if (!"1".equals(data.get("v"))) {
            return;
        }
        String grantId = data.get("gid");
        String ciphertext = data.get("ct");
        PushRelayClient.DecryptedEnvelope decrypted = relay.decryptForGrant(grantId, ciphertext);
        if (decrypted == null) {
            return;
        }
        TrayNotifier.Action action = TrayNotifier.readEnvelope(decrypted.json, decrypted.ownerBackendId);
        TrayNotifier notifier = new TrayNotifier(new AndroidTray(appCtx), TrayStateStore.getInstance(appCtx));
        notifier.apply(action, PushPlugin.appIsForeground(), System.currentTimeMillis(), () -> relay.hasGrant(grantId));
    }

    @Override
    public void onRegistered(@NonNull String fid) {
        final Context appCtx = getApplicationContext();
        rememberFid(appCtx, fid);
        RELAY_IO.execute(() -> {
            try {
                boolean confirmed = PushRelayClient.getInstance(appCtx)
                        .startChallengeIfNeeded("android", fid, System.currentTimeMillis(), false);
                if (confirmed) {
                    PushPlugin.notifyEnrollmentChanged();
                }
            } catch (IOException e) {
                Log.w(TAG, "push FID enrollment challenge failed", e);
            }
        });
    }

    @Override
    public void onUnregistered(@NonNull String fid) {
        rememberFid(getApplicationContext(), "");
    }

    static void rememberFid(Context context, String fid) {
        prefs(context).edit().putString(KEY_FID, fid == null ? "" : fid).apply();
    }

    static String rememberedFid(Context context) {
        return prefs(context).getString(KEY_FID, "");
    }

    private static SharedPreferences prefs(Context context) {
        return context.getApplicationContext().getSharedPreferences(PREFS, Context.MODE_PRIVATE);
    }
}
