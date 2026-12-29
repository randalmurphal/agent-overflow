package dev.agentoverflow.app.push;

import android.content.Context;
import android.content.SharedPreferences;
import android.util.Log;

import androidx.annotation.NonNull;

import com.google.firebase.messaging.FirebaseMessagingService;
import com.google.firebase.messaging.RemoteMessage;

import java.io.IOException;
import java.util.Map;

/**
 * Receives all FCM data-only messages on Android:
 * <ol>
 *   <li>Relay enrollment/rotation silent verification challenges ({@code type=verify}).</li>
 *   <li>End-to-end encrypted notification envelopes ({@code v=1, gid, ct}).</li>
 * </ol>
 *
 * <p>E2EE push is the single background alert producer on Android. Decrypted
 * envelopes pass through {@link TrayNotifier} + {@link TrayStateStore} for
 * monotonic revision/expiry gating and 3-channel routing.
 */
public class PushMessagingService extends FirebaseMessagingService {

    private static final String TAG = "AOPush";
    static final String PREFS = "dev.agentoverflow.app.push";
    static final String KEY_ADDRESS = "address";

    @Override
    public void onMessageReceived(@NonNull RemoteMessage message) {
        Map<String, String> data = message.getData();
        if (data == null || data.isEmpty()) {
            return;
        }
        PushRelayClient relay = PushRelayClient.forContext(this);
        if ("verify".equals(data.get("type"))) {
            String requestId = data.get("rid");
            String nonce = data.get("n");
            try {
                if (relay.handleVerificationPush(requestId, nonce)) {
                    PushPlugin.notifyEnrollmentChanged();
                }
            } catch (IOException e) {
                Log.w(TAG, "push verification confirmation failed", e);
            }
            return;
        }

        if (!"1".equals(data.get("v"))) {
            return;
        }
        String grantId = data.get("gid");
        String ciphertext = data.get("ct");
        String envelopeJson = relay.decryptForGrant(grantId, ciphertext);
        if (envelopeJson == null) {
            return;
        }
        TrayNotifier.Action action = TrayNotifier.readEnvelope(envelopeJson);
        TrayNotifier notifier = new TrayNotifier(new AndroidTray(this), TrayStateStore.forContext(this));
        notifier.apply(action, PushPlugin.appIsForeground(), System.currentTimeMillis());
    }

    @Override
    public void onNewToken(@NonNull String token) {
        rememberAddress(this, token);
        PushRelayClient relay = PushRelayClient.forContext(this);
        try {
            relay.startChallengeIfNeeded("android", token);
        } catch (IOException e) {
            Log.w(TAG, "push address rotation challenge failed", e);
        }
    }

    static void rememberAddress(Context context, String address) {
        prefs(context).edit().putString(KEY_ADDRESS, address).apply();
    }

    static String rememberedAddress(Context context) {
        return prefs(context).getString(KEY_ADDRESS, "");
    }

    private static SharedPreferences prefs(Context context) {
        return context.getApplicationContext().getSharedPreferences(PREFS, Context.MODE_PRIVATE);
    }
}
