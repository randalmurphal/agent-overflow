package dev.agentoverflow.app.push;

import android.content.Context;
import android.content.SharedPreferences;

import org.json.JSONArray;
import org.json.JSONException;
import org.json.JSONObject;

import java.io.IOException;
import java.security.GeneralSecurityException;
import java.util.ArrayList;
import java.util.HashMap;
import java.util.Iterator;
import java.util.List;
import java.util.Map;
import java.util.concurrent.TimeUnit;

import dev.agentoverflow.app.BuildConfig;
import okhttp3.MediaType;
import okhttp3.OkHttpClient;
import okhttp3.Request;
import okhttp3.RequestBody;
import okhttp3.Response;

/**
 * Process-wide native client for the Agent Overflow push relay
 * ({@code cmd/ao-push-relay}).
 *
 * <p>Key invariants:
 * <ul>
 *   <li>Single process instance ({@link #getInstance}) sharing one OkHttpClient and state lock.</li>
 *   <li>Network I/O never holds the state lock; post-HTTP commits reload fresh state and merge conditionally.</li>
 *   <li>First-enrollment race safe: if the silent verification push arrives before HTTP 202 returns
 *       {@code installationId}/{@code mgmtSecret}, the nonce is stashed under the lock and confirmed
 *       immediately once HTTP 202 lands.</li>
 *   <li>Lifecycle recovery: re-confirms periodically before installation TTL or dead-address staleness,
 *       re-mints grants before expiry or on Keystore unwrap failure, and resets cleanly on relay 404/401.</li>
 *   <li>Every decrypted envelope is bound back to the grant's owning {@code backendId}.</li>
 * </ul>
 */
final class PushRelayClient {

    private static final String PREFS = "dev.agentoverflow.app.push.relay";
    private static final String KEY_STATE = "state_json";
    private static final MediaType JSON = MediaType.get("application/json; charset=utf-8");

    /** Renew cached grants 14 days before relay 90-day expiry. */
    static final long GRANT_RENEW_MARGIN_MS = 14L * 24 * 60 * 60 * 1000;
    /** Periodically re-confirm installation every 7 days to refresh 180-day TTL and heal dead addresses. */
    static final long RECONFIRM_INTERVAL_MS = 7L * 24 * 60 * 60 * 1000;
    /** Renew installation at least 30 days before its relay TTL. */
    static final long INSTALL_RENEW_MARGIN_MS = 30L * 24 * 60 * 60 * 1000;
    /** Coalesce repeat challenge starts while a pending verification push is still valid. */
    static final long PENDING_CHALLENGE_TTL_MS = 2L * 60 * 1000;

    private static volatile PushRelayClient INSTANCE;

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

    static final class DecryptedEnvelope {
        final String json;
        final String ownerBackendId;

        DecryptedEnvelope(String json, String ownerBackendId) {
            this.json = json;
            this.ownerBackendId = ownerBackendId;
        }
    }

    private final String baseUrl;
    private final OkHttpClient http;
    private final TrayStateStore.KV kv;
    private final PushCrypto.KeyWrapper keyWrapper;
    private final Object stateLock = new Object();

    // Single-flight challenge tracking and per-slot detach fencing (guarded by stateLock).
    private String inFlightChallengeAddress = "";
    private final Map<String, Long> slotGenerations = new HashMap<>();

    PushRelayClient(String baseUrl, OkHttpClient http, TrayStateStore.KV kv, PushCrypto.KeyWrapper keyWrapper) {
        this.baseUrl = baseUrl.endsWith("/") ? baseUrl.substring(0, baseUrl.length() - 1) : baseUrl;
        this.http = http;
        this.kv = kv;
        this.keyWrapper = keyWrapper;
    }

    static PushRelayClient getInstance(Context context) {
        PushRelayClient current = INSTANCE;
        if (current != null) {
            return current;
        }
        synchronized (PushRelayClient.class) {
            if (INSTANCE == null) {
                SharedPreferences prefs = context.getApplicationContext()
                        .getSharedPreferences(PREFS, Context.MODE_PRIVATE);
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
                INSTANCE = new PushRelayClient(
                        BuildConfig.PUSH_RELAY_URL,
                        client,
                        kv,
                        new PushCrypto.AndroidKeystoreWrapper());
            }
            return INSTANCE;
        }
    }

    boolean isConfirmedFresh(String address, long nowMs) {
        synchronized (stateLock) {
            return isConfirmedFreshLocked(loadState(), address, nowMs);
        }
    }

    private static boolean isConfirmedFreshLocked(JSONObject state, String address, long nowMs) {
        String instId = state.optString("installationId", "");
        String confirmed = state.optString("confirmedAddress", "");
        if (instId.isEmpty() || confirmed.isEmpty() || !confirmed.equals(address)) {
            return false;
        }
        long confirmedAt = state.optLong("confirmedAt", 0L);
        if (confirmedAt > 0 && nowMs - confirmedAt >= RECONFIRM_INTERVAL_MS) {
            return false;
        }
        long instExp = state.optLong("installationExpiresAt", 0L);
        if (instExp > 0 && nowMs >= instExp - INSTALL_RENEW_MARGIN_MS) {
            return false;
        }
        return true;
    }

    /**
     * Ensures {@code address} is enrolled and freshly confirmed with the relay.
     * Single-flight per address; automatically recovers from relay 404/401
     * installation expiry and completes confirmation immediately if the silent
     * push arrived before HTTP 202 returned.
     */
    boolean startChallengeIfNeeded(String platform, String address, long nowMs, boolean forceReconfirm)
            throws IOException {
        if (address == null || address.isEmpty()) {
            return false;
        }
        flushPendingRevokes();

        String instId;
        String mgmtSecret;
        String requestId;
        synchronized (stateLock) {
            JSONObject state = loadState();
            if (!forceReconfirm && isConfirmedFreshLocked(state, address, nowMs)) {
                return true;
            }
            if (address.equals(inFlightChallengeAddress)) {
                return false;
            }
            // Coalesce while a previous verification challenge for this exact
            // address is still within its 2-minute window so multiple startup
            // triggers never overwrite pendingRequestId or burn the 3/min limit.
            String existingPendingReq = state.optString("pendingRequestId", "");
            String existingPendingAddr = state.optString("pendingAddress", "");
            long pendingCreatedAt = state.optLong("pendingCreatedAt", 0L);
            if (!forceReconfirm
                    && !existingPendingReq.isEmpty()
                    && address.equals(existingPendingAddr)
                    && pendingCreatedAt > 0L
                    && nowMs - pendingCreatedAt < PENDING_CHALLENGE_TTL_MS) {
                return false;
            }
            inFlightChallengeAddress = address;
            instId = state.optString("installationId", "");
            mgmtSecret = state.optString("mgmtSecret", "");
            requestId = PushCrypto.randomToken(16);
            try {
                state.put("pendingRequestId", requestId);
                state.put("pendingAddress", address);
                state.put("pendingCreatedAt", nowMs);
                state.remove("stashedVerifyRequestId");
                state.remove("stashedVerifyNonce");
                saveState(state);
            } catch (JSONException e) {
                inFlightChallengeAddress = "";
                throw new IOException("save pending challenge", e);
            }
        }

        try {
            return executeChallenge(platform, address, instId, mgmtSecret, requestId, nowMs, true);
        } finally {
            synchronized (stateLock) {
                if (address.equals(inFlightChallengeAddress)) {
                    inFlightChallengeAddress = "";
                }
            }
        }
    }

    private boolean executeChallenge(
            String platform,
            String address,
            String instId,
            String mgmtSecret,
            String requestId,
            long nowMs,
            boolean allowResetRetry) throws IOException {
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

        Request.Builder rb = new Request.Builder()
                .url(baseUrl + "/v1/installations/challenge")
                .post(RequestBody.create(body.toString(), JSON));
        if (!instId.isEmpty() && !mgmtSecret.isEmpty()) {
            rb.header("X-AO-Authorization", "Bearer " + mgmtSecret);
        }
        int code;
        String respText;
        try (Response resp = http.newCall(rb.build()).execute()) {
            code = resp.code();
            respText = resp.body() != null ? resp.body().string() : "";
        } catch (IOException netErr) {
            clearPendingChallengeIfMatch(requestId);
            throw netErr;
        }

        // Installation expired or deleted on relay: reset local state and
        // start fresh once so enrollment self-heals.
        if (!instId.isEmpty() && (code == 404 || code == 401) && allowResetRetry) {
            String freshReqId = PushCrypto.randomToken(16);
            synchronized (stateLock) {
                resetInstallationLocked(loadState(), freshReqId, address, nowMs);
            }
            return executeChallenge(platform, address, "", "", freshReqId, nowMs, false);
        }
        if (code < 200 || code >= 300) {
            // Clear pendingRequestId on failure so a subsequent retry can start
            // a clean challenge instead of coalescing behind a failed HTTP call.
            clearPendingChallengeIfMatch(requestId);
            throw new IOException("relay challenge failed: HTTP " + code);
        }

        String returnedId;
        String returnedSecret;
        try {
            JSONObject ans = new JSONObject(respText);
            returnedId = ans.optString("installationId", "");
            returnedSecret = ans.optString("mgmtSecret", "");
        } catch (JSONException e) {
            throw new IOException("decode challenge response", e);
        }

        // Merge installation credentials into FRESH state under lock and check
        // whether a fast silent push already stashed the nonce for requestId.
        String stashedNonce = null;
        String effectiveId;
        String effectiveSecret;
        String effectiveAddress;
        synchronized (stateLock) {
            JSONObject fresh = loadState();
            if (!requestId.equals(fresh.optString("pendingRequestId", ""))) {
                return isConfirmedFreshLocked(fresh, address, nowMs);
            }
            try {
                if (!returnedId.isEmpty()) {
                    fresh.put("installationId", returnedId);
                }
                if (!returnedSecret.isEmpty()) {
                    fresh.put("mgmtSecret", returnedSecret);
                }
                if (requestId.equals(fresh.optString("stashedVerifyRequestId", ""))) {
                    stashedNonce = fresh.optString("stashedVerifyNonce", "");
                    fresh.remove("stashedVerifyRequestId");
                    fresh.remove("stashedVerifyNonce");
                }
                saveState(fresh);
            } catch (JSONException e) {
                throw new IOException("save challenge response", e);
            }
            effectiveId = fresh.optString("installationId", "");
            effectiveSecret = fresh.optString("mgmtSecret", "");
            effectiveAddress = fresh.optString("pendingAddress", address);
        }

        if (stashedNonce != null && !stashedNonce.isEmpty()) {
            return confirmWithRelay(effectiveId, effectiveSecret, requestId, stashedNonce, effectiveAddress, nowMs);
        }
        return false;
    }

    /**
     * Handles a silent verification push from FCM. Rejects unsolicited
     * {@code requestId}s. If HTTP 202 has not returned credentials yet,
     * stashes the nonce under lock so {@link #executeChallenge} confirms it
     * immediately on receipt.
     */
    boolean handleVerificationPush(String requestId, String nonce, long nowMs) throws IOException {
        if (requestId == null || requestId.isEmpty() || nonce == null || nonce.isEmpty()) {
            return false;
        }
        String instId;
        String mgmtSecret;
        String pendingAddr;
        synchronized (stateLock) {
            JSONObject state = loadState();
            String pendingReq = state.optString("pendingRequestId", "");
            if (pendingReq.isEmpty() || !pendingReq.equals(requestId)) {
                return false;
            }
            instId = state.optString("installationId", "");
            mgmtSecret = state.optString("mgmtSecret", "");
            pendingAddr = state.optString("pendingAddress", "");
            if (instId.isEmpty() || mgmtSecret.isEmpty()) {
                // Silent push beat HTTP 202: stash nonce for executeChallenge.
                try {
                    state.put("stashedVerifyRequestId", requestId);
                    state.put("stashedVerifyNonce", nonce);
                    saveState(state);
                } catch (JSONException ignored) {
                }
                return false;
            }
        }
        return confirmWithRelay(instId, mgmtSecret, requestId, nonce, pendingAddr, nowMs);
    }

    private boolean confirmWithRelay(
            String instId,
            String mgmtSecret,
            String requestId,
            String nonce,
            String pendingAddr,
            long nowMs) throws IOException {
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
                .header("X-AO-Authorization", "Bearer " + mgmtSecret)
                .post(RequestBody.create(body.toString(), JSON))
                .build();
        int code;
        String respText;
        try (Response resp = http.newCall(req).execute()) {
            code = resp.code();
            respText = resp.body() != null ? resp.body().string() : "";
        } catch (IOException netErr) {
            clearPendingChallengeIfMatch(requestId);
            throw netErr;
        }
        if (code < 200 || code >= 300) {
            clearPendingChallengeIfMatch(requestId);
            return false;
        }
        long instExpiresAt = 0L;
        try {
            JSONObject ans = new JSONObject(respText);
            instExpiresAt = ans.optLong("expiresAt", 0L);
        } catch (JSONException ignored) {
        }

        synchronized (stateLock) {
            JSONObject fresh = loadState();
            if (!requestId.equals(fresh.optString("pendingRequestId", ""))) {
                return false;
            }
            try {
                fresh.put("confirmedAddress", pendingAddr);
                fresh.put("confirmedAt", nowMs);
                if (instExpiresAt > 0) {
                    fresh.put("installationExpiresAt", instExpiresAt);
                }
                fresh.remove("pendingRequestId");
                fresh.remove("pendingAddress");
                fresh.remove("pendingCreatedAt");
                fresh.remove("stashedVerifyRequestId");
                fresh.remove("stashedVerifyNonce");
                saveState(fresh);
            } catch (JSONException e) {
                throw new IOException("save confirmed state", e);
            }
        }
        flushPendingRevokes();
        return true;
    }

    /**
     * Returns an existing fresh grant for {@code backendId}, or mints a new
     * grant if absent, nearing expiry, or if Keystore unwrap failed.
     *
     * <p>When renewing a still-unexpired grant within {@link #GRANT_RENEW_MARGIN_MS},
     * the old grant stays usable until {@link #confirmGrantRegistered} retires it
     * after the host records the replacement (and if the relay is unreachable,
     * the still-valid old grant is returned without destroying it).
     */
    GrantProvision provisionGrant(String backendId, long nowMs) throws IOException, GeneralSecurityException {
        if (backendId == null || backendId.isEmpty()) {
            throw new IOException("provisionGrant requires a non-empty backendId");
        }
        String slot = normalizeBackendSlot(backendId);
        String instId;
        String mgmtSecret;
        long startGen;
        GrantProvision usableFallback = null;
        String retiringOldGrantId = "";
        String retiringOldWrappedKey = "";
        synchronized (stateLock) {
            startGen = slotGenerationLocked(slot);
            JSONObject state = loadState();
            instId = state.optString("installationId", "");
            mgmtSecret = state.optString("mgmtSecret", "");
            if (instId.isEmpty() || mgmtSecret.isEmpty() || state.optString("confirmedAddress", "").isEmpty()) {
                throw new IOException("installation is not enrolled at relay");
            }
            JSONObject grants = state.optJSONObject("grants");
            JSONObject existing = grants != null ? grants.optJSONObject(slot) : null;
            if (existing != null) {
                String gid = existing.optString("grantId", "");
                String sec = existing.optString("sendSecret", "");
                String wrapped = existing.optString("wrappedKey", "");
                long exp = existing.optLong("expiresAt", 0L);
                boolean fresh = exp == 0L || nowMs < exp - GRANT_RENEW_MARGIN_MS;
                boolean stillUsable = exp == 0L || nowMs < exp;
                if (!gid.isEmpty() && !sec.isEmpty() && !wrapped.isEmpty()) {
                    try {
                        byte[] rawKey = keyWrapper.unwrap(wrapped);
                        GrantProvision existingProv = new GrantProvision("android", gid, sec, PushCrypto.encodeKey(rawKey));
                        if (fresh) {
                            return existingProv;
                        }
                        if (stillUsable) {
                            // Keep old usable grant alive until replacement succeeds
                            // AND the host acknowledges RegisterPushGrant.
                            usableFallback = existingProv;
                            retiringOldGrantId = gid;
                            retiringOldWrappedKey = wrapped;
                        } else {
                            // Truly expired: retire immediately before minting.
                            grants.remove(slot);
                            enqueuePendingRevokeLocked(state, gid);
                            enqueuePendingRevokeLocked(state, existing.optString("prevGrantId", ""));
                            try {
                                state.put("grants", grants);
                                saveState(state);
                            } catch (JSONException ignored) {
                            }
                        }
                    } catch (GeneralSecurityException unwrapErr) {
                        // Lost Keystore key: retire unreadable grant before minting.
                        grants.remove(slot);
                        enqueuePendingRevokeLocked(state, gid);
                        enqueuePendingRevokeLocked(state, existing.optString("prevGrantId", ""));
                        try {
                            state.put("grants", grants);
                            saveState(state);
                        } catch (JSONException ignored) {
                        }
                    }
                }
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
                .header("X-AO-Authorization", "Bearer " + mgmtSecret)
                .post(RequestBody.create(body.toString(), JSON))
                .build();
        int code;
        String respText;
        try (Response resp = http.newCall(req).execute()) {
            code = resp.code();
            respText = resp.body() != null ? resp.body().string() : "";
        } catch (IOException netErr) {
            if (usableFallback != null) {
                return usableFallback;
            }
            throw netErr;
        }
        if (code == 404 || code == 401 || code == 409) {
            // Installation expired or address marked dead on relay: clear
            // confirmation so the next enrollment cycle re-confirms cleanly.
            synchronized (stateLock) {
                JSONObject fresh = loadState();
                if (code == 404 || code == 401) {
                    resetInstallationLocked(fresh, "", "", 0L);
                } else {
                    fresh.remove("confirmedAddress");
                    fresh.remove("confirmedAt");
                    saveState(fresh);
                }
            }
            throw new IOException("REENROLL_REQUIRED: relay grant requires re-enrollment: HTTP " + code);
        }
        if (code < 200 || code >= 300) {
            if (usableFallback != null) {
                return usableFallback;
            }
            throw new IOException("relay create grant failed: HTTP " + code);
        }

        String grantId;
        String sendSecret;
        long expiresAt;
        try {
            JSONObject ans = new JSONObject(respText);
            grantId = ans.getString("grantId");
            sendSecret = ans.getString("sendSecret");
            expiresAt = ans.optLong("expiresAt", 0L);
        } catch (JSONException e) {
            throw new IOException("decode create grant response", e);
        }

        byte[] rawKey = PushCrypto.generateKey();
        String wrapped = keyWrapper.wrap(rawKey);
        boolean detachedMidFlight = false;
        synchronized (stateLock) {
            JSONObject fresh = loadState();
            if (slotGenerationLocked(slot) != startGen) {
                // Backend detached while POST /v1/grants was in flight: do not
                // commit the grant; enqueue immediate relay revocation instead.
                enqueuePendingRevokeLocked(fresh, grantId);
                saveState(fresh);
                detachedMidFlight = true;
            } else {
                JSONObject grants = fresh.optJSONObject("grants");
                if (grants == null) {
                    grants = new JSONObject();
                }
                JSONObject prevEntry = grants.optJSONObject(slot);
                String stalePrevId = prevEntry != null ? prevEntry.optString("prevGrantId", "") : "";
                try {
                    JSONObject entry = new JSONObject();
                    entry.put("grantId", grantId);
                    entry.put("sendSecret", sendSecret);
                    entry.put("wrappedKey", wrapped);
                    entry.put("expiresAt", expiresAt);
                    entry.put("backendId", backendId);
                    if (!retiringOldGrantId.isEmpty() && !retiringOldGrantId.equals(grantId)) {
                        entry.put("prevGrantId", retiringOldGrantId);
                        entry.put("prevWrappedKey", retiringOldWrappedKey);
                    }
                    if (!stalePrevId.isEmpty() && !stalePrevId.equals(retiringOldGrantId) && !stalePrevId.equals(grantId)) {
                        enqueuePendingRevokeLocked(fresh, stalePrevId);
                    }
                    grants.put(slot, entry);
                    fresh.put("grants", grants);
                    saveState(fresh);
                } catch (JSONException e) {
                    throw new IOException("save grant", e);
                }
            }
        }
        flushPendingRevokes();
        if (detachedMidFlight) {
            throw new IOException("backend detached while provisioning grant");
        }
        return new GrantProvision("android", grantId, sendSecret, PushCrypto.encodeKey(rawKey));
    }

    /**
     * Retires any superseded prior grant for {@code backendId} once the host
     * has acknowledged {@code grantId} via {@code RegisterPushGrant}.
     */
    void confirmGrantRegistered(String backendId, String grantId) {
        if (backendId == null || backendId.isEmpty() || grantId == null || grantId.isEmpty()) {
            return;
        }
        String slot = normalizeBackendSlot(backendId);
        synchronized (stateLock) {
            JSONObject state = loadState();
            JSONObject grants = state.optJSONObject("grants");
            JSONObject entry = grants != null ? grants.optJSONObject(slot) : null;
            if (entry == null || !grantId.equals(entry.optString("grantId", ""))) {
                return;
            }
            String prevId = entry.optString("prevGrantId", "");
            if (prevId.isEmpty()) {
                return;
            }
            entry.remove("prevGrantId");
            entry.remove("prevWrappedKey");
            enqueuePendingRevokeLocked(state, prevId);
            try {
                grants.put(slot, entry);
                state.put("grants", grants);
                saveState(state);
            } catch (JSONException ignored) {
            }
        }
    }

    /**
     * Synchronously advances the slot generation (fencing any in-flight
     * {@link #provisionGrant}), wipes the local grant key, and persists its
     * grantId to the offline revoke queue. Must run BEFORE cancelling tray
     * notifications so no concurrent FCM message can post after cleanup.
     */
    void revokeLocalKeyAndQueue(String backendId) {
        String slot = normalizeBackendSlot(backendId);
        synchronized (stateLock) {
            slotGenerations.put(slot, slotGenerationLocked(slot) + 1L);
            JSONObject state = loadState();
            JSONObject grants = state.optJSONObject("grants");
            if (grants == null) {
                return;
            }
            JSONObject existing = grants.optJSONObject(slot);
            grants.remove(slot);
            try {
                state.put("grants", grants);
                if (existing != null) {
                    enqueuePendingRevokeLocked(state, existing.optString("grantId", ""));
                    enqueuePendingRevokeLocked(state, existing.optString("prevGrantId", ""));
                }
                saveState(state);
            } catch (JSONException ignored) {
            }
        }
    }

    /** Reports whether {@code grantId} is still locally authorized (not revoked). */
    boolean hasGrant(String grantId) {
        if (grantId == null || grantId.isEmpty()) {
            return false;
        }
        synchronized (stateLock) {
            JSONObject state = loadState();
            JSONObject grants = state.optJSONObject("grants");
            if (grants == null) {
                return false;
            }
            Iterator<String> slots = grants.keys();
            while (slots.hasNext()) {
                JSONObject entry = grants.optJSONObject(slots.next());
                if (entry == null) {
                    continue;
                }
                if (grantId.equals(entry.optString("grantId", ""))
                        || grantId.equals(entry.optString("prevGrantId", ""))) {
                    return true;
                }
            }
            return false;
        }
    }

    void revokeGrant(String backendId) {
        revokeLocalKeyAndQueue(backendId);
        flushPendingRevokes();
    }

    /** Flushes pending unilateral grant revocations queued while offline. */
    void flushPendingRevokes() {
        String mgmtSecret;
        List<String> toRevoke = new ArrayList<>();
        synchronized (stateLock) {
            JSONObject state = loadState();
            mgmtSecret = state.optString("mgmtSecret", "");
            JSONArray pending = state.optJSONArray("pendingRevokes");
            if (mgmtSecret.isEmpty() || pending == null || pending.length() == 0) {
                return;
            }
            for (int i = 0; i < pending.length(); i++) {
                String gid = pending.optString(i, "");
                if (!gid.isEmpty()) {
                    toRevoke.add(gid);
                }
            }
        }

        List<String> completed = new ArrayList<>();
        for (String grantId : toRevoke) {
            Request req = new Request.Builder()
                    .url(baseUrl + "/v1/grants/" + grantId)
                    .header("X-AO-Authorization", "Bearer " + mgmtSecret)
                    .delete()
                    .build();
            try (Response resp = http.newCall(req).execute()) {
                if (resp.code() == 204 || resp.code() == 200 || resp.code() == 404 || resp.code() == 401) {
                    completed.add(grantId);
                }
            } catch (IOException ignored) {
            }
        }
        if (completed.isEmpty()) {
            return;
        }
        synchronized (stateLock) {
            JSONObject fresh = loadState();
            JSONArray pending = fresh.optJSONArray("pendingRevokes");
            if (pending == null) {
                return;
            }
            JSONArray next = new JSONArray();
            for (int i = 0; i < pending.length(); i++) {
                String gid = pending.optString(i, "");
                if (!gid.isEmpty() && !completed.contains(gid)) {
                    next.put(gid);
                }
            }
            try {
                fresh.put("pendingRevokes", next);
                saveState(fresh);
            } catch (JSONException ignored) {
            }
        }
    }

    /**
     * Decrypts an E2EE payload for {@code grantId} and returns both the
     * plaintext JSON and the grant's owning {@code backendId} so callers can
     * verify backend isolation.
     */
    DecryptedEnvelope decryptForGrant(String grantId, String ciphertext) {
        if (grantId == null || grantId.isEmpty() || ciphertext == null || ciphertext.isEmpty()) {
            return null;
        }
        String wrapped = null;
        String ownerBackendId = "";
        synchronized (stateLock) {
            JSONObject state = loadState();
            JSONObject grants = state.optJSONObject("grants");
            if (grants == null) {
                return null;
            }
            Iterator<String> slots = grants.keys();
            while (slots.hasNext()) {
                JSONObject entry = grants.optJSONObject(slots.next());
                if (entry == null) {
                    continue;
                }
                if (grantId.equals(entry.optString("grantId", ""))) {
                    wrapped = entry.optString("wrappedKey", "");
                    ownerBackendId = entry.optString("backendId", "");
                    break;
                }
                if (grantId.equals(entry.optString("prevGrantId", ""))) {
                    wrapped = entry.optString("prevWrappedKey", "");
                    ownerBackendId = entry.optString("backendId", "");
                    break;
                }
            }
        }
        if (wrapped == null || wrapped.isEmpty()) {
            return null;
        }
        try {
            byte[] rawKey = keyWrapper.unwrap(wrapped);
            String json = PushCrypto.decryptEnvelope(grantId, rawKey, ciphertext);
            return new DecryptedEnvelope(json, ownerBackendId);
        } catch (GeneralSecurityException | IllegalArgumentException e) {
            return null;
        }
    }

    private void clearPendingChallengeIfMatch(String requestId) {
        if (requestId == null || requestId.isEmpty()) {
            return;
        }
        synchronized (stateLock) {
            JSONObject fresh = loadState();
            if (requestId.equals(fresh.optString("pendingRequestId", ""))) {
                fresh.remove("pendingRequestId");
                fresh.remove("pendingAddress");
                fresh.remove("pendingCreatedAt");
                fresh.remove("stashedVerifyRequestId");
                fresh.remove("stashedVerifyNonce");
                saveState(fresh);
            }
        }
    }

    private long slotGenerationLocked(String slot) {
        Long g = slotGenerations.get(slot);
        return g == null ? 0L : g;
    }

    private void resetInstallationLocked(JSONObject state, String pendingReqId, String pendingAddr, long pendingCreatedAt) {
        state.remove("installationId");
        state.remove("mgmtSecret");
        state.remove("confirmedAddress");
        state.remove("confirmedAt");
        state.remove("installationExpiresAt");
        state.remove("grants");
        state.remove("pendingRevokes");
        state.remove("stashedVerifyRequestId");
        state.remove("stashedVerifyNonce");
        try {
            if (!pendingReqId.isEmpty()) {
                state.put("pendingRequestId", pendingReqId);
                state.put("pendingAddress", pendingAddr);
                state.put("pendingCreatedAt", pendingCreatedAt);
            } else {
                state.remove("pendingRequestId");
                state.remove("pendingAddress");
                state.remove("pendingCreatedAt");
            }
        } catch (JSONException ignored) {
        }
        saveState(state);
    }

    private static void enqueuePendingRevokeLocked(JSONObject state, String grantId) {
        if (grantId == null || grantId.isEmpty()) {
            return;
        }
        JSONArray pending = state.optJSONArray("pendingRevokes");
        if (pending == null) {
            pending = new JSONArray();
        }
        for (int i = 0; i < pending.length(); i++) {
            if (grantId.equals(pending.optString(i, ""))) {
                return;
            }
        }
        pending.put(grantId);
        try {
            state.put("pendingRevokes", pending);
        } catch (JSONException ignored) {
        }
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
