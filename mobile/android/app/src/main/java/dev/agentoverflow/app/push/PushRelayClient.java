package dev.agentoverflow.app.push;

import android.content.Context;
import android.content.SharedPreferences;

import org.json.JSONArray;
import org.json.JSONException;
import org.json.JSONObject;

import java.io.IOException;
import java.security.GeneralSecurityException;
import java.util.ArrayList;
import java.util.Iterator;
import java.util.List;
import java.util.concurrent.TimeUnit;

import okhttp3.MediaType;
import okhttp3.OkHttpClient;
import okhttp3.Request;
import okhttp3.RequestBody;
import okhttp3.Response;

/**
 * Native client for the Agent Overflow push relay ({@code cmd/ao-push-relay}).
 *
 * <p>Owns:
 * <ul>
 *   <li>Installation enrollment and address rotation via silent-push receipt challenge/confirm.</li>
 *   <li>Per-backend revocable grant minting + Keystore-wrapped AES-256-GCM key storage.</li>
 *   <li>Unilateral grant revocation with a persisted offline pending-revoke retry queue.</li>
 *   <li>E2EE envelope decryption by {@code grantId} for {@link PushMessagingService}.</li>
 * </ul>
 */
final class PushRelayClient {

    static final String DEFAULT_RELAY_URL = "https://push.agentoverflow.dev";
    private static final String PREFS = "dev.agentoverflow.app.push.relay";
    private static final String KEY_STATE = "state_json";
    private static final MediaType JSON = MediaType.get("application/json; charset=utf-8");

    static final class GrantProvision {
        final String platform;
        final String grantId;
        final String sendSecret;
        final String encKeyB64;

        GrantProvision(String platform, String grantId, String sendSecret, String encKeyB64) {
            this.platform = platform;
            this.grantId = grantId;
            this.sendSecret = sendSecret;
            this.encKeyB64 = encKeyB64;
        }
    }

    private final String baseUrl;
    private final OkHttpClient http;
    private final TrayStateStore.KV kv;
    private final PushCrypto.KeyWrapper keyWrapper;

    PushRelayClient(String baseUrl, OkHttpClient http, TrayStateStore.KV kv, PushCrypto.KeyWrapper keyWrapper) {
        this.baseUrl = baseUrl.endsWith("/") ? baseUrl.substring(0, baseUrl.length() - 1) : baseUrl;
        this.http = http;
        this.kv = kv;
        this.keyWrapper = keyWrapper;
    }

    static PushRelayClient forContext(Context context) {
        SharedPreferences prefs = context.getApplicationContext().getSharedPreferences(PREFS, Context.MODE_PRIVATE);
        TrayStateStore.KV kv = new TrayStateStore.KV() {
            @Override
            public String get(String key) {
                return prefs.getString(key, "");
            }

            @Override
            public void put(String key, String value) {
                prefs.edit().putString(key, value).apply();
            }
        };
        OkHttpClient client = new OkHttpClient.Builder()
                .connectTimeout(10, TimeUnit.SECONDS)
                .readTimeout(15, TimeUnit.SECONDS)
                .writeTimeout(10, TimeUnit.SECONDS)
                .build();
        return new PushRelayClient(DEFAULT_RELAY_URL, client, kv, new PushCrypto.AndroidKeystoreWrapper());
    }

    synchronized boolean isConfirmedFor(String address) {
        JSONObject state = loadState();
        String confirmed = state.optString("confirmedAddress", "");
        String instId = state.optString("installationId", "");
        return !instId.isEmpty() && !confirmed.isEmpty() && confirmed.equals(address);
    }

    /**
     * Initiates installation enrollment or address rotation for {@code address}
     * if not already confirmed for it. Persists the locally initiated
     * {@code requestId} before calling the relay so {@link #handleVerificationPush}
     * refuses unsolicited challenges.
     */
    synchronized boolean startChallengeIfNeeded(String platform, String address) throws IOException {
        if (address == null || address.isEmpty()) {
            return false;
        }
        flushPendingRevokesLocked();
        if (isConfirmedFor(address)) {
            return true;
        }
        JSONObject state = loadState();
        String instId = state.optString("installationId", "");
        String mgmtSecret = state.optString("mgmtSecret", "");
        String requestId = PushCrypto.randomToken(16);

        JSONObject body = new JSONObject();
        try {
            if (!instId.isEmpty()) {
                body.put("installationId", instId);
            }
            body.put("platform", platform);
            body.put("address", address);
            body.put("requestId", requestId);
        } catch (JSONException e) {
            throw new IOException("encode challenge request", e);
        }

        // Persist pending request BEFORE network call so a fast silent push
        // arriving before the HTTP response returns still matches requestId.
        try {
            state.put("pendingRequestId", requestId);
            state.put("pendingAddress", address);
            saveState(state);
        } catch (JSONException e) {
            throw new IOException("save pending challenge", e);
        }

        Request.Builder rb = new Request.Builder()
                .url(baseUrl + "/v1/installations/challenge")
                .post(RequestBody.create(body.toString(), JSON));
        if (!instId.isEmpty() && !mgmtSecret.isEmpty()) {
            rb.header("Authorization", "Bearer " + mgmtSecret);
        }
        try (Response resp = http.newCall(rb.build()).execute()) {
            String respText = resp.body() != null ? resp.body().string() : "";
            if (!resp.isSuccessful()) {
                throw new IOException("relay challenge failed: HTTP " + resp.code());
            }
            JSONObject ans = new JSONObject(respText);
            String returnedId = ans.optString("installationId", "");
            String returnedSecret = ans.optString("mgmtSecret", "");
            if (!returnedId.isEmpty()) {
                state.put("installationId", returnedId);
            }
            if (!returnedSecret.isEmpty()) {
                state.put("mgmtSecret", returnedSecret);
            }
            saveState(state);
            return false; // Awaiting silent verification push confirmation.
        } catch (JSONException e) {
            throw new IOException("decode challenge response", e);
        }
    }

    /**
     * Confirms a locally initiated challenge using the nonce delivered via
     * silent push. Refuses unsolicited challenges whose {@code requestId} does
     * not match our pending request.
     */
    synchronized boolean handleVerificationPush(String requestId, String nonce) throws IOException {
        if (requestId == null || requestId.isEmpty() || nonce == null || nonce.isEmpty()) {
            return false;
        }
        JSONObject state = loadState();
        String pendingReq = state.optString("pendingRequestId", "");
        String pendingAddr = state.optString("pendingAddress", "");
        String instId = state.optString("installationId", "");
        String mgmtSecret = state.optString("mgmtSecret", "");
        if (pendingReq.isEmpty() || !pendingReq.equals(requestId) || instId.isEmpty() || mgmtSecret.isEmpty()) {
            return false;
        }

        JSONObject body = new JSONObject();
        try {
            body.put("installationId", instId);
            body.put("requestId", requestId);
            body.put("nonce", nonce);
        } catch (JSONException e) {
            throw new IOException("encode confirm request", e);
        }
        Request req = new Request.Builder()
                .url(baseUrl + "/v1/installations/confirm")
                .header("Authorization", "Bearer " + mgmtSecret)
                .post(RequestBody.create(body.toString(), JSON))
                .build();
        try (Response resp = http.newCall(req).execute()) {
            if (!resp.isSuccessful()) {
                return false;
            }
            state.put("confirmedAddress", pendingAddr);
            state.remove("pendingRequestId");
            state.remove("pendingAddress");
            saveState(state);
            flushPendingRevokesLocked();
            return true;
        } catch (JSONException e) {
            throw new IOException("save confirmed state", e);
        }
    }

    /**
     * Returns an existing grant for {@code backendId}, or mints a fresh
     * revocable grant at the relay and stores a Keystore-wrapped 32-byte
     * AES-256-GCM key for it.
     */
    synchronized GrantProvision provisionGrant(String backendId) throws IOException, GeneralSecurityException {
        String slot = normalizeBackendSlot(backendId);
        JSONObject state = loadState();
        String instId = state.optString("installationId", "");
        String mgmtSecret = state.optString("mgmtSecret", "");
        if (instId.isEmpty() || mgmtSecret.isEmpty() || state.optString("confirmedAddress", "").isEmpty()) {
            throw new IOException("installation is not enrolled at relay");
        }

        JSONObject grants = state.optJSONObject("grants");
        if (grants == null) {
            grants = new JSONObject();
        }
        JSONObject existing = grants.optJSONObject(slot);
        if (existing != null) {
            String gid = existing.optString("grantId", "");
            String sec = existing.optString("sendSecret", "");
            String wrapped = existing.optString("wrappedKey", "");
            if (!gid.isEmpty() && !sec.isEmpty() && !wrapped.isEmpty()) {
                byte[] rawKey = keyWrapper.unwrap(wrapped);
                return new GrantProvision("android", gid, sec, PushCrypto.encodeKey(rawKey));
            }
        }

        JSONObject body = new JSONObject();
        try {
            body.put("installationId", instId);
        } catch (JSONException e) {
            throw new IOException("encode create grant", e);
        }
        Request req = new Request.Builder()
                .url(baseUrl + "/v1/grants")
                .header("Authorization", "Bearer " + mgmtSecret)
                .post(RequestBody.create(body.toString(), JSON))
                .build();
        try (Response resp = http.newCall(req).execute()) {
            String respText = resp.body() != null ? resp.body().string() : "";
            if (!resp.isSuccessful()) {
                throw new IOException("relay create grant failed: HTTP " + resp.code());
            }
            JSONObject ans = new JSONObject(respText);
            String grantId = ans.getString("grantId");
            String sendSecret = ans.getString("sendSecret");
            byte[] rawKey = PushCrypto.generateKey();
            String wrapped = keyWrapper.wrap(rawKey);

            JSONObject entry = new JSONObject();
            entry.put("grantId", grantId);
            entry.put("sendSecret", sendSecret);
            entry.put("wrappedKey", wrapped);
            grants.put(slot, entry);
            state.put("grants", grants);
            saveState(state);
            return new GrantProvision("android", grantId, sendSecret, PushCrypto.encodeKey(rawKey));
        } catch (JSONException e) {
            throw new IOException("decode create grant response", e);
        }
    }

    /**
     * Immediately deletes the local key for {@code backendId}, queues the
     * grant ID for relay revocation, and attempts immediate HTTP DELETE. If
     * offline, the grant ID remains persisted until flushed on next contact.
     */
    synchronized void revokeGrant(String backendId) {
        String slot = normalizeBackendSlot(backendId);
        JSONObject state = loadState();
        JSONObject grants = state.optJSONObject("grants");
        if (grants == null) {
            flushPendingRevokesLocked();
            return;
        }
        JSONObject existing = grants.optJSONObject(slot);
        grants.remove(slot);
        try {
            state.put("grants", grants);
            if (existing != null) {
                String grantId = existing.optString("grantId", "");
                if (!grantId.isEmpty()) {
                    JSONArray pending = state.optJSONArray("pendingRevokes");
                    if (pending == null) {
                        pending = new JSONArray();
                    }
                    pending.put(grantId);
                    state.put("pendingRevokes", pending);
                }
            }
            saveState(state);
        } catch (JSONException ignored) {
            return;
        }
        flushPendingRevokesLocked();
    }

    /** Flushes any pending unilateral grant revocations queued while offline. */
    synchronized void flushPendingRevokes() {
        flushPendingRevokesLocked();
    }

    private void flushPendingRevokesLocked() {
        JSONObject state = loadState();
        String mgmtSecret = state.optString("mgmtSecret", "");
        JSONArray pending = state.optJSONArray("pendingRevokes");
        if (mgmtSecret.isEmpty() || pending == null || pending.length() == 0) {
            return;
        }
        List<String> remaining = new ArrayList<>();
        for (int i = 0; i < pending.length(); i++) {
            String grantId = pending.optString(i, "");
            if (grantId.isEmpty()) {
                continue;
            }
            Request req = new Request.Builder()
                    .url(baseUrl + "/v1/grants/" + grantId)
                    .header("Authorization", "Bearer " + mgmtSecret)
                    .delete()
                    .build();
            try (Response resp = http.newCall(req).execute()) {
                if (resp.code() != 204 && resp.code() != 200 && resp.code() != 404) {
                    remaining.add(grantId);
                }
            } catch (IOException e) {
                remaining.add(grantId);
            }
        }
        try {
            JSONArray next = new JSONArray();
            for (String g : remaining) {
                next.put(g);
            }
            state.put("pendingRevokes", next);
            saveState(state);
        } catch (JSONException ignored) {
        }
    }

    /**
     * Looks up the locally stored wrapped AES-256-GCM key for {@code grantId}
     * and decrypts the E2EE push payload. Returns {@code null} if the grant is
     * unknown or revoked locally (fail closed).
     */
    synchronized String decryptForGrant(String grantId, String ciphertext) {
        if (grantId == null || grantId.isEmpty() || ciphertext == null || ciphertext.isEmpty()) {
            return null;
        }
        JSONObject state = loadState();
        JSONObject grants = state.optJSONObject("grants");
        if (grants == null) {
            return null;
        }
        Iterator<String> slots = grants.keys();
        while (slots.hasNext()) {
            JSONObject entry = grants.optJSONObject(slots.next());
            if (entry != null && grantId.equals(entry.optString("grantId", ""))) {
                String wrapped = entry.optString("wrappedKey", "");
                if (wrapped.isEmpty()) {
                    return null;
                }
                try {
                    byte[] rawKey = keyWrapper.unwrap(wrapped);
                    return PushCrypto.decryptEnvelope(grantId, rawKey, ciphertext);
                } catch (GeneralSecurityException | IllegalArgumentException e) {
                    return null;
                }
            }
        }
        return null;
    }

    private static String normalizeBackendSlot(String backendId) {
        return (backendId == null || backendId.isEmpty()) ? "__home__" : backendId;
    }

    private JSONObject loadState() {
        String raw = kv.get(KEY_STATE);
        if (raw == null || raw.isEmpty()) {
            return new JSONObject();
        }
        try {
            return new JSONObject(raw);
        } catch (JSONException e) {
            return new JSONObject();
        }
    }

    private void saveState(JSONObject state) {
        kv.put(KEY_STATE, state.toString());
    }
}
