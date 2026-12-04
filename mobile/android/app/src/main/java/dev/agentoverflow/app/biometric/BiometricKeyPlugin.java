package dev.agentoverflow.app.biometric;

import android.content.Context;
import android.content.SharedPreferences;
import android.content.pm.PackageManager;
import android.os.Build;
import android.security.keystore.KeyGenParameterSpec;
import android.security.keystore.KeyInfo;
import android.security.keystore.KeyPermanentlyInvalidatedException;
import android.security.keystore.KeyProperties;
import android.util.Log;

import androidx.annotation.NonNull;
import androidx.biometric.BiometricManager;
import androidx.biometric.BiometricPrompt;
import androidx.core.content.ContextCompat;
import androidx.fragment.app.FragmentActivity;

import com.getcapacitor.JSArray;
import com.getcapacitor.JSObject;
import com.getcapacitor.Plugin;
import com.getcapacitor.PluginCall;
import com.getcapacitor.PluginMethod;
import com.getcapacitor.annotation.CapacitorPlugin;

import java.security.KeyFactory;
import java.security.KeyPair;
import java.security.KeyPairGenerator;
import java.security.KeyStore;
import java.security.PrivateKey;
import java.security.ProviderException;
import java.security.PublicKey;
import java.security.SecureRandom;
import java.security.Signature;
import java.security.interfaces.ECPublicKey;
import java.security.spec.ECGenParameterSpec;
import java.util.Collections;
import java.util.Enumeration;
import java.util.HashSet;
import java.util.Set;
import java.util.concurrent.atomic.AtomicBoolean;
import java.util.concurrent.atomic.AtomicReference;

/**
 * Hardware-backed, biometric-gated EC P-256 step-up signing key plugin.
 *
 * <p>Each paired backend receives an isolated Android Keystore EC P-256 key
 * whose hardware backing is verified via {@link KeyInfo} (StrongBox preferred,
 * TEE fallback; software-only keys are rejected). Enrollment stages each
 * candidate under a fresh candidate alias, durably records recovery metadata
 * via synchronous {@link SharedPreferences.Editor#commit()} before returning
 * the signed challenge, and promotes the candidate only on
 * {@link #commitEnrollment(PluginCall)} before retiring any previous active key.
 *
 * <p>Authentication policy:
 * <ul>
 *   <li>API 30+: {@code AUTH_BIOMETRIC_STRONG | AUTH_DEVICE_CREDENTIAL} with
 *       timeout {@code 0} (every signature requires fresh user verification;
 *       Android exempts keys permitting {@code AUTH_DEVICE_CREDENTIAL} from
 *       biometric-enrollment invalidation, while lock-screen removal still
 *       invalidates the key).</li>
 *   <li>API 26-29: validity duration {@code -1} with
 *       {@code setInvalidatedByBiometricEnrollment(true)}, unlocked via
 *       {@code BIOMETRIC_STRONG} {@code CryptoObject}.</li>
 * </ul>
 *
 * <p>Ordinary WebView device-key signing and the offline {@code LockScreen}
 * remain completely separate from this plugin.
 */
@CapacitorPlugin(name = "BiometricKey")
public class BiometricKeyPlugin extends Plugin {

    private static final String LOG_TAG = "BiometricKeyPlugin";
    private static final String ANDROID_KEYSTORE = "AndroidKeyStore";
    private static final String SIGNATURE_ALGORITHM = "SHA256withECDSA";
    private static final String HARDWARE_PROBE_ALIAS = "ao_stepup_hw_probe";
    private static final String PREFS_NAME = "ao_biometric_step_up_v1";
    private static final String PREF_ACTIVE_PREFIX = "active:";
    private static final String PREF_PENDING_SET_PREFIX = "pending_set:";

    private static final String ERR_UNAVAILABLE = "unavailable";
    private static final String ERR_IN_PROGRESS = "in_progress";
    private static final String ERR_CANCELLED = "cancelled";
    private static final String ERR_LOCKOUT = "lockout";
    private static final String ERR_KEY_INVALIDATED = "key_invalidated";
    private static final String ERR_KEY_MISSING = "key_missing";
    private static final String ERR_FAILED = "failed";

    private final BiometricKeyCodec.PromptGate promptGate = new BiometricKeyCodec.PromptGate();
    private final AtomicReference<Runnable> activeTeardown = new AtomicReference<>(null);
    private final SecureRandom secureRandom = new SecureRandom();
    // Serializes all SharedPreferences + Keystore slot read-modify-write
    // transitions across Capacitor's plugin executor and the UI-thread
    // BiometricPrompt callbacks.
    private final Object slotLock = new Object();
    // Process-local cache of whether Android Keystore actually backs EC P-256
    // keys in hardware (StrongBox or TEE), verified via KeyInfo.
    private volatile Boolean cachedHardwareKeystore;

    @Override
    protected void handleOnDestroy() {
        Runnable teardown = activeTeardown.getAndSet(null);
        if (teardown != null) {
            teardown.run();
        }
        super.handleOnDestroy();
    }

    @PluginMethod
    public void isAvailable(PluginCall call) {
        Context context = getContext();
        int authStatus = BiometricManager.from(context).canAuthenticate(allowedAuthenticators());
        boolean authAvailable = authStatus == BiometricManager.BIOMETRIC_SUCCESS;
        boolean hardwareKeystore = authAvailable && hasHardwareBackedKeystore();
        boolean available = authAvailable && hardwareKeystore;
        boolean strongBox = hardwareKeystore
                && Build.VERSION.SDK_INT >= Build.VERSION_CODES.P
                && context.getPackageManager().hasSystemFeature(PackageManager.FEATURE_STRONGBOX_KEYSTORE);
        String reason = !authAvailable
                ? availabilityReason(authStatus)
                : (hardwareKeystore ? "ok" : "no_hardware_keystore");

        JSObject ret = new JSObject();
        ret.put("available", available);
        ret.put("strongBoxSupported", strongBox);
        ret.put("reason", reason);
        call.resolve(ret);
    }

    @PluginMethod
    public void hasKey(PluginCall call) {
        String logicalAlias = call.getString("alias", "");
        try {
            JSObject ret = new JSObject();
            synchronized (slotLock) {
                KeyStore ks = loadKeyStore();
                String activeAlias = resolveActiveKeystoreAlias(logicalAlias, ks);
                ECPublicKey activePub = activeAlias != null ? readEcPublicKey(ks, activeAlias) : null;
                if (activePub != null) {
                    ret.put("exists", true);
                    ret.put("publicKeyJwk", BiometricKeyCodec.ecPublicKeyToJwkJson(activePub));
                    ret.put("publicKeyThumbprint", BiometricKeyCodec.jwkThumbprint(activePub));
                } else {
                    ret.put("exists", false);
                }

                JSArray pendingArray = new JSArray();
                Set<String> rawEntries = getPendingEntries(logicalAlias);
                Set<String> retained = new HashSet<>();
                Set<String> seenCandidateIds = new HashSet<>();
                boolean pruned = false;
                for (String entry : rawEntries) {
                    BiometricKeyCodec.PendingEntry parsed = BiometricKeyCodec.parsePendingEntry(entry);
                    if (parsed == null) {
                        pruned = true;
                        continue;
                    }
                    try {
                        String pendingAlias = BiometricKeyCodec.candidateKeystoreAlias(logicalAlias, parsed.candidateId);
                        ECPublicKey pendingPub = readEcPublicKey(ks, pendingAlias);
                        if (pendingPub != null) {
                            JSObject item = new JSObject();
                            item.put("candidateId", parsed.candidateId);
                            item.put("publicKeyThumbprint", BiometricKeyCodec.jwkThumbprint(pendingPub));
                            item.put("createdAtMs", parsed.createdAtMs);
                            if (!parsed.ceremonyId.isEmpty()) {
                                item.put("ceremonyId", parsed.ceremonyId);
                            }
                            pendingArray.put(item);
                            retained.add(entry);
                            seenCandidateIds.add(parsed.candidateId);
                        } else {
                            pruned = true;
                        }
                    } catch (IllegalArgumentException ignored) {
                        pruned = true;
                    }
                }
                if (pruned) {
                    commitPendingEntries(logicalAlias, retained);
                }
                // Also surface any Keystore-owned candidate aliases for this
                // logicalAlias not currently in the active slot or prefs journal
                // (e.g. after crash/storage reset) so authoritative sync can
                // discover and clean them up.
                String activeId = getActiveCandidateId(logicalAlias);
                Enumeration<String> ksAliases = ks.aliases();
                while (ksAliases.hasMoreElements()) {
                    String ksAlias = ksAliases.nextElement();
                    String discoveredId = BiometricKeyCodec.extractCandidateId(logicalAlias, ksAlias);
                    if (discoveredId == null
                            || discoveredId.equals(activeId)
                            || seenCandidateIds.contains(discoveredId)) {
                        continue;
                    }
                    ECPublicKey orphanPub = readEcPublicKey(ks, ksAlias);
                    if (orphanPub != null) {
                        JSObject item = new JSObject();
                        item.put("candidateId", discoveredId);
                        item.put("publicKeyThumbprint", BiometricKeyCodec.jwkThumbprint(orphanPub));
                        item.put("createdAtMs", 0L);
                        pendingArray.put(item);
                        seenCandidateIds.add(discoveredId);
                    }
                }
                if (pendingArray.length() > 0) {
                    ret.put("pendingCandidates", pendingArray);
                }
            }
            call.resolve(ret);
        } catch (Exception e) {
            call.reject("failed to inspect biometric step-up key: " + e.getMessage(), ERR_FAILED, e);
        }
    }

    @PluginMethod
    public void enrollKey(PluginCall call) {
        if (!promptGate.tryAcquire()) {
            call.reject("another biometric confirmation is already in progress", ERR_IN_PROGRESS);
            return;
        }
        String logicalAlias = call.getString("alias", "");
        String challengeB64 = call.getString("challenge", "");
        String ceremonyId = call.getString("ceremonyId", "");
        String title = call.getString("title", "Confirm sensitive action");
        String subtitle = call.getString("subtitle", "Enable hardware-backed biometric confirmation");

        byte[] challengeBytes;
        try {
            challengeBytes = BiometricKeyCodec.decodeBase64Url(challengeB64);
            BiometricKeyCodec.encodePendingEntry("0123456789abcdef0123456789abcdef", 0L, ceremonyId);
        } catch (IllegalArgumentException e) {
            promptGate.release();
            call.reject("invalid enrollment challenge or ceremonyId", ERR_FAILED, e);
            return;
        }

        Context context = getContext();
        if (BiometricManager.from(context).canAuthenticate(allowedAuthenticators())
                != BiometricManager.BIOMETRIC_SUCCESS) {
            promptGate.release();
            call.reject("biometric hardware confirmation is not available", ERR_UNAVAILABLE);
            return;
        }

        FragmentActivity activity = getActivity();
        if (activity == null || activity.isFinishing() || activity.isDestroyed()) {
            promptGate.release();
            call.reject("activity unavailable for biometric prompt", ERR_UNAVAILABLE);
            return;
        }

        String candidateId = randomHex(16);
        String candidateAlias = BiometricKeyCodec.candidateKeystoreAlias(logicalAlias, candidateId);
        long createdAtMs = System.currentTimeMillis();

        // Durably journal the candidate BEFORE generating the Keystore keypair
        // so process death before onSigned cannot strand an undiscoverable alias.
        synchronized (slotLock) {
            if (!addPendingCandidateDurable(logicalAlias, candidateId, createdAtMs, ceremonyId)) {
                promptGate.release();
                call.reject("failed to persist staged biometric key metadata", ERR_FAILED);
                return;
            }
        }

        GeneratedKey generated;
        Signature signature;
        try {
            generated = generateHardwareKeyPair(candidateAlias, challengeBytes);
            signature = Signature.getInstance(SIGNATURE_ALGORITHM);
            signature.initSign(generated.keyPair.getPrivate());
        } catch (HardwareKeyUnavailableException e) {
            cleanupStagedCandidate(logicalAlias, candidateId, candidateAlias);
            promptGate.release();
            call.reject(e.getMessage(), ERR_UNAVAILABLE, e);
            return;
        } catch (Exception e) {
            cleanupStagedCandidate(logicalAlias, candidateId, candidateAlias);
            promptGate.release();
            call.reject("failed to generate hardware step-up key: " + e.getMessage(), ERR_FAILED, e);
            return;
        }

        String publicKeyJwk;
        String publicKeyThumbprint;
        try {
            ECPublicKey ecPub = (ECPublicKey) generated.keyPair.getPublic();
            publicKeyJwk = BiometricKeyCodec.ecPublicKeyToJwkJson(ecPub);
            publicKeyThumbprint = BiometricKeyCodec.jwkThumbprint(ecPub);
        } catch (Exception e) {
            cleanupStagedCandidate(logicalAlias, candidateId, candidateAlias);
            promptGate.release();
            call.reject("failed to encode enrolled public key: " + e.getMessage(), ERR_FAILED, e);
            return;
        }

        presentCryptoPrompt(activity, title, subtitle, signature, new CryptoSignCallback() {
            @Override
            public void onSigned(Signature unlockedSignature) {
                try {
                    unlockedSignature.update(challengeBytes);
                    byte[] rawSig = BiometricKeyCodec.derToRaw64(unlockedSignature.sign());

                    JSObject ret = new JSObject();
                    ret.put("candidateId", candidateId);
                    ret.put("publicKeyJwk", publicKeyJwk);
                    ret.put("publicKeyThumbprint", publicKeyThumbprint);
                    ret.put("signature", BiometricKeyCodec.encodeBase64Url(rawSig));
                    ret.put("keyLevel", generated.keyLevel);
                    call.resolve(ret);
                } catch (Exception e) {
                    cleanupStagedCandidate(logicalAlias, candidateId, candidateAlias);
                    call.reject("failed to sign enrollment challenge: " + e.getMessage(), ERR_FAILED, e);
                } finally {
                    promptGate.release();
                }
            }

            @Override
            public void onError(String code, String message) {
                // Remove only the staged candidate alias so any existing active
                // or pending signing keys remain completely untouched.
                cleanupStagedCandidate(logicalAlias, candidateId, candidateAlias);
                promptGate.release();
                call.reject(message, code);
            }
        });
    }

    @PluginMethod
    public void commitEnrollment(PluginCall call) {
        String logicalAlias = call.getString("alias", "");
        String candidateId = call.getString("candidateId", "");
        try {
            String candidateAlias = BiometricKeyCodec.candidateKeystoreAlias(logicalAlias, candidateId);
            String legacyAlias = BiometricKeyCodec.keystoreAlias(logicalAlias);
            synchronized (slotLock) {
                KeyStore ks = loadKeyStore();
                if (!ks.containsAlias(candidateAlias)) {
                    call.reject("staged biometric step-up key is missing", ERR_KEY_MISSING);
                    return;
                }
                String previousActiveId = getActiveCandidateId(logicalAlias);

                // Durably commit the new active pointer before retiring the old key.
                if (!promoteActiveCandidateDurable(logicalAlias, candidateId)) {
                    call.reject("failed to persist committed biometric step-up key metadata", ERR_FAILED);
                    return;
                }

                if (previousActiveId != null && !previousActiveId.equals(candidateId)) {
                    deleteCandidateQuietly(logicalAlias, previousActiveId);
                }
                if (ks.containsAlias(legacyAlias)) {
                    deleteAliasQuietly(legacyAlias);
                }
            }
            JSObject ret = new JSObject();
            ret.put("committed", true);
            call.resolve(ret);
        } catch (IllegalArgumentException e) {
            call.reject("invalid candidateId", ERR_FAILED, e);
        } catch (Exception e) {
            call.reject("failed to commit biometric step-up key: " + e.getMessage(), ERR_FAILED, e);
        }
    }

    @PluginMethod
    public void discardEnrollment(PluginCall call) {
        String logicalAlias = call.getString("alias", "");
        String candidateId = call.getString("candidateId", "");
        try {
            String candidateAlias = BiometricKeyCodec.candidateKeystoreAlias(logicalAlias, candidateId);
            synchronized (slotLock) {
                String activeId = getActiveCandidateId(logicalAlias);
                // Delete the Keystore entry BEFORE removing the pending journal
                // record so a Keystore deletion failure remains observable and
                // retryable on the next sync rather than stranding the alias.
                if (!candidateId.equals(activeId)) {
                    KeyStore ks = loadKeyStore();
                    if (ks.containsAlias(candidateAlias)) {
                        ks.deleteEntry(candidateAlias);
                    }
                }
                if (!removePendingCandidateDurable(logicalAlias, candidateId)) {
                    call.reject("failed to update staged biometric key metadata", ERR_FAILED);
                    return;
                }
            }
            JSObject ret = new JSObject();
            ret.put("discarded", true);
            call.resolve(ret);
        } catch (IllegalArgumentException e) {
            call.reject("invalid candidateId", ERR_FAILED, e);
        } catch (Exception e) {
            call.reject("failed to discard staged biometric step-up key: " + e.getMessage(), ERR_FAILED, e);
        }
    }

    @PluginMethod
    public void signChallenge(PluginCall call) {
        if (!promptGate.tryAcquire()) {
            call.reject("another biometric confirmation is already in progress", ERR_IN_PROGRESS);
            return;
        }
        String logicalAlias = call.getString("alias", "");
        String challengeB64 = call.getString("challenge", "");
        String title = call.getString("title", "Confirm sensitive action");
        String subtitle = call.getString("subtitle", "Verify with biometrics to continue");

        byte[] challengeBytes;
        try {
            challengeBytes = BiometricKeyCodec.decodeBase64Url(challengeB64);
        } catch (IllegalArgumentException e) {
            promptGate.release();
            call.reject("invalid step-up challenge", ERR_FAILED, e);
            return;
        }

        FragmentActivity activity = getActivity();
        if (activity == null || activity.isFinishing() || activity.isDestroyed()) {
            promptGate.release();
            call.reject("activity unavailable for biometric prompt", ERR_UNAVAILABLE);
            return;
        }

        Signature signature;
        String activeAlias = null;
        try {
            synchronized (slotLock) {
                KeyStore ks = loadKeyStore();
                activeAlias = resolveActiveKeystoreAlias(logicalAlias, ks);
                if (activeAlias == null || !ks.containsAlias(activeAlias)) {
                    promptGate.release();
                    call.reject("no hardware step-up key enrolled for this computer", ERR_KEY_MISSING);
                    return;
                }
                PrivateKey privateKey = (PrivateKey) ks.getKey(activeAlias, null);
                if (privateKey == null) {
                    promptGate.release();
                    call.reject("no hardware step-up key enrolled for this computer", ERR_KEY_MISSING);
                    return;
                }
                signature = Signature.getInstance(SIGNATURE_ALGORITHM);
                signature.initSign(privateKey);
            }
        } catch (KeyPermanentlyInvalidatedException e) {
            synchronized (slotLock) {
                if (activeAlias != null) {
                    deleteAliasQuietly(activeAlias);
                }
                clearActiveCandidateIdDurable(logicalAlias);
            }
            promptGate.release();
            call.reject("hardware step-up key was invalidated", ERR_KEY_INVALIDATED, e);
            return;
        } catch (Exception e) {
            promptGate.release();
            call.reject("failed to initialize hardware signature: " + e.getMessage(), ERR_FAILED, e);
            return;
        }

        presentCryptoPrompt(activity, title, subtitle, signature, new CryptoSignCallback() {
            @Override
            public void onSigned(Signature unlockedSignature) {
                try {
                    unlockedSignature.update(challengeBytes);
                    byte[] rawSig = BiometricKeyCodec.derToRaw64(unlockedSignature.sign());
                    JSObject ret = new JSObject();
                    ret.put("signature", BiometricKeyCodec.encodeBase64Url(rawSig));
                    call.resolve(ret);
                } catch (Exception e) {
                    call.reject("failed to sign step-up challenge: " + e.getMessage(), ERR_FAILED, e);
                } finally {
                    promptGate.release();
                }
            }

            @Override
            public void onError(String code, String message) {
                promptGate.release();
                call.reject(message, code);
            }
        });
    }

    @PluginMethod
    public void deleteKey(PluginCall call) {
        String logicalAlias = call.getString("alias", "");
        String expectedThumbprint = call.getString("expectedThumbprint", "");
        boolean targeted = expectedThumbprint != null && !expectedThumbprint.isEmpty();
        try {
            boolean deleted = false;
            synchronized (slotLock) {
                KeyStore ks = loadKeyStore();
                String activeId = getActiveCandidateId(logicalAlias);
                if (targeted) {
                    boolean activeDeleted = false;
                    if (activeId != null) {
                        try {
                            String activeAlias = BiometricKeyCodec.candidateKeystoreAlias(logicalAlias, activeId);
                            ECPublicKey activePub = readEcPublicKey(ks, activeAlias);
                            if (activePub != null
                                    && expectedThumbprint.equals(BiometricKeyCodec.jwkThumbprint(activePub))) {
                                ks.deleteEntry(activeAlias);
                                if (!clearActiveCandidateIdDurable(logicalAlias)) {
                                    call.reject("failed to clear biometric step-up key metadata", ERR_FAILED);
                                    return;
                                }
                                activeDeleted = true;
                                deleted = true;
                            }
                        } catch (IllegalArgumentException ignored) {
                        }
                    }
                    Set<String> retainedPending = new HashSet<>();
                    boolean pendingChanged = false;
                    for (String entry : getPendingEntries(logicalAlias)) {
                        BiometricKeyCodec.PendingEntry parsed = BiometricKeyCodec.parsePendingEntry(entry);
                        if (parsed == null) {
                            pendingChanged = true;
                            continue;
                        }
                        if (parsed.candidateId.equals(activeId)) {
                            if (activeDeleted) {
                                pendingChanged = true;
                            } else {
                                retainedPending.add(entry);
                            }
                            continue;
                        }
                        try {
                            String pendingAlias = BiometricKeyCodec.candidateKeystoreAlias(logicalAlias, parsed.candidateId);
                            ECPublicKey pendingPub = readEcPublicKey(ks, pendingAlias);
                            if (pendingPub != null
                                    && expectedThumbprint.equals(BiometricKeyCodec.jwkThumbprint(pendingPub))) {
                                ks.deleteEntry(pendingAlias);
                                pendingChanged = true;
                                deleted = true;
                            } else {
                                retainedPending.add(entry);
                            }
                        } catch (IllegalArgumentException ignored) {
                            pendingChanged = true;
                        }
                    }
                    if (pendingChanged && !commitPendingEntries(logicalAlias, retainedPending)) {
                        call.reject("failed to update staged biometric key metadata", ERR_FAILED);
                        return;
                    }
                    // Also delete any unjournaled Keystore candidate for this
                    // logicalAlias whose public key matches expectedThumbprint.
                    Enumeration<String> ksAliases = ks.aliases();
                    while (ksAliases.hasMoreElements()) {
                        String ksAlias = ksAliases.nextElement();
                        String discoveredId = BiometricKeyCodec.extractCandidateId(logicalAlias, ksAlias);
                        if (discoveredId == null) {
                            continue;
                        }
                        ECPublicKey pub = readEcPublicKey(ks, ksAlias);
                        if (pub != null && expectedThumbprint.equals(BiometricKeyCodec.jwkThumbprint(pub))) {
                            ks.deleteEntry(ksAlias);
                            deleted = true;
                        }
                    }
                    String legacyAlias = BiometricKeyCodec.keystoreAlias(logicalAlias);
                    ECPublicKey legacyPub = readEcPublicKey(ks, legacyAlias);
                    if (legacyPub != null
                            && expectedThumbprint.equals(BiometricKeyCodec.jwkThumbprint(legacyPub))) {
                        ks.deleteEntry(legacyAlias);
                        deleted = true;
                    }
                } else {
                    if (activeId != null) {
                        try {
                            String activeAlias = BiometricKeyCodec.candidateKeystoreAlias(logicalAlias, activeId);
                            if (ks.containsAlias(activeAlias)) {
                                ks.deleteEntry(activeAlias);
                                deleted = true;
                            }
                        } catch (IllegalArgumentException ignored) {
                        }
                    }
                    for (String entry : getPendingEntries(logicalAlias)) {
                        BiometricKeyCodec.PendingEntry parsed = BiometricKeyCodec.parsePendingEntry(entry);
                        if (parsed == null || parsed.candidateId.equals(activeId)) {
                            continue;
                        }
                        try {
                            String pendingAlias = BiometricKeyCodec.candidateKeystoreAlias(logicalAlias, parsed.candidateId);
                            if (ks.containsAlias(pendingAlias)) {
                                ks.deleteEntry(pendingAlias);
                                deleted = true;
                            }
                        } catch (IllegalArgumentException ignored) {
                        }
                    }
                    // Sweep any remaining Keystore-owned candidate aliases for
                    // this logicalAlias so detach/removal never leaves orphans.
                    Enumeration<String> ksAliases = ks.aliases();
                    while (ksAliases.hasMoreElements()) {
                        String ksAlias = ksAliases.nextElement();
                        if (BiometricKeyCodec.extractCandidateId(logicalAlias, ksAlias) != null) {
                            ks.deleteEntry(ksAlias);
                            deleted = true;
                        }
                    }
                    String legacyAlias = BiometricKeyCodec.keystoreAlias(logicalAlias);
                    if (ks.containsAlias(legacyAlias)) {
                        ks.deleteEntry(legacyAlias);
                        deleted = true;
                    }
                    if (!clearAllSlotsDurable(logicalAlias)) {
                        call.reject("failed to clear biometric step-up key metadata", ERR_FAILED);
                        return;
                    }
                }
            }
            JSObject ret = new JSObject();
            ret.put("deleted", deleted);
            call.resolve(ret);
        } catch (Exception e) {
            call.reject("failed to delete biometric step-up key: " + e.getMessage(), ERR_FAILED, e);
        }
    }

    private interface CryptoSignCallback {
        void onSigned(Signature unlockedSignature);
        void onError(String code, String message);
    }

    private void presentCryptoPrompt(
            FragmentActivity activity,
            String title,
            String subtitle,
            Signature signature,
            CryptoSignCallback callback
    ) {
        AtomicBoolean settled = new AtomicBoolean(false);
        Runnable settleCancelled = () -> {
            if (settled.compareAndSet(false, true)) {
                callback.onError(ERR_CANCELLED, "biometric prompt interrupted by activity teardown");
            }
        };
        activeTeardown.set(settleCancelled);

        activity.runOnUiThread(() -> {
            if (settled.get()) {
                return;
            }
            // AndroidX Biometric 1.1.0 returns silently without invoking any
            // callback if fragment state is already saved when authenticate()
            // is called. Fail fast so PromptGate and the JS promise never wedge.
            if (activity.isFinishing()
                    || activity.isDestroyed()
                    || activity.getSupportFragmentManager().isStateSaved()) {
                activeTeardown.compareAndSet(settleCancelled, null);
                if (settled.compareAndSet(false, true)) {
                    callback.onError(ERR_UNAVAILABLE, "activity state saved; retry when app is foregrounded");
                }
                return;
            }
            try {
                BiometricPrompt.PromptInfo.Builder info = new BiometricPrompt.PromptInfo.Builder()
                        .setTitle(title)
                        .setSubtitle(subtitle)
                        .setAllowedAuthenticators(allowedAuthenticators());
                if (Build.VERSION.SDK_INT < Build.VERSION_CODES.R) {
                    // API 26-29 BiometricPrompt forbids DEVICE_CREDENTIAL with
                    // CryptoObject and requires a negative button label.
                    info.setNegativeButtonText("Cancel");
                }
                BiometricPrompt prompt = new BiometricPrompt(
                        activity,
                        ContextCompat.getMainExecutor(activity),
                        new BiometricPrompt.AuthenticationCallback() {
                            @Override
                            public void onAuthenticationSucceeded(@NonNull BiometricPrompt.AuthenticationResult result) {
                                activeTeardown.compareAndSet(settleCancelled, null);
                                if (!settled.compareAndSet(false, true)) {
                                    return;
                                }
                                BiometricPrompt.CryptoObject crypto = result.getCryptoObject();
                                Signature unlocked = crypto != null ? crypto.getSignature() : null;
                                if (unlocked == null) {
                                    callback.onError(ERR_FAILED, "biometric prompt returned no signature object");
                                    return;
                                }
                                callback.onSigned(unlocked);
                            }

                            @Override
                            public void onAuthenticationError(int errorCode, @NonNull CharSequence errString) {
                                activeTeardown.compareAndSet(settleCancelled, null);
                                if (!settled.compareAndSet(false, true)) {
                                    return;
                                }
                                callback.onError(mapPromptErrorCode(errorCode), errString.toString());
                            }
                        }
                );
                prompt.authenticate(info.build(), new BiometricPrompt.CryptoObject(signature));
            } catch (Exception e) {
                activeTeardown.compareAndSet(settleCancelled, null);
                if (settled.compareAndSet(false, true)) {
                    callback.onError(ERR_FAILED, "failed to display biometric prompt: " + e.getMessage());
                }
            }
        });
    }

    private static final class HardwareKeyUnavailableException extends Exception {
        HardwareKeyUnavailableException(String message) {
            super(message);
        }
    }

    private static final class GeneratedKey {
        final KeyPair keyPair;
        final String keyLevel;

        GeneratedKey(KeyPair keyPair, String keyLevel) {
            this.keyPair = keyPair;
            this.keyLevel = keyLevel;
        }
    }

    /**
     * Verifies once per process whether Android Keystore backs EC P-256 keys
     * in hardware (StrongBox or TEE) via {@link KeyInfo}, matching the exact
     * authenticated key-generation contract enforced by
     * {@link #enrollKey(PluginCall)} without invoking {@code BiometricPrompt}.
     * Checks any existing enrolled key first so a transient keygen failure
     * cannot disable an already-enrolled device.
     */
    private boolean hasHardwareBackedKeystore() {
        Boolean cached = cachedHardwareKeystore;
        if (cached != null) {
            return cached;
        }
        synchronized (slotLock) {
            if (cachedHardwareKeystore != null) {
                return cachedHardwareKeystore;
            }
            if (hasExistingHardwareKey()) {
                cachedHardwareKeystore = Boolean.TRUE;
                return true;
            }
            try {
                if (Build.VERSION.SDK_INT >= Build.VERSION_CODES.P
                        && getContext().getPackageManager().hasSystemFeature(PackageManager.FEATURE_STRONGBOX_KEYSTORE)) {
                    try {
                        KeyPair kp = generateKeyPairWithOptions(HARDWARE_PROBE_ALIAS, null, true, false);
                        verifyHardwareKeyLevel(kp.getPrivate(), true);
                        cachedHardwareKeystore = Boolean.TRUE;
                        return true;
                    } catch (ProviderException ignored) {
                        deleteHardwareProbeAlias();
                    }
                }
                KeyPair kp = generateKeyPairWithOptions(HARDWARE_PROBE_ALIAS, null, false, false);
                verifyHardwareKeyLevel(kp.getPrivate(), false);
                cachedHardwareKeystore = Boolean.TRUE;
                return true;
            } catch (HardwareKeyUnavailableException e) {
                cachedHardwareKeystore = Boolean.FALSE;
                return false;
            } catch (Exception e) {
                Log.w(LOG_TAG, "hardware keystore availability probe failed", e);
                return false;
            } finally {
                deleteHardwareProbeAlias();
            }
        }
    }

    private boolean hasExistingHardwareKey() {
        try {
            KeyStore ks = loadKeyStore();
            Enumeration<String> aliases = ks.aliases();
            while (aliases.hasMoreElements()) {
                String alias = aliases.nextElement();
                if (!alias.startsWith("ao_stepup_") || HARDWARE_PROBE_ALIAS.equals(alias)) {
                    continue;
                }
                try {
                    java.security.Key key = ks.getKey(alias, null);
                    if (key instanceof PrivateKey) {
                        verifyHardwareKeyLevel((PrivateKey) key, false);
                        return true;
                    }
                } catch (Exception ignored) {
                    // Skip unreadable or invalidated entries and continue checking.
                }
            }
        } catch (Exception e) {
            Log.w(LOG_TAG, "failed to inspect existing biometric keys for hardware availability", e);
        }
        return false;
    }

    private void deleteHardwareProbeAlias() {
        try {
            KeyStore ks = loadKeyStore();
            if (ks.containsAlias(HARDWARE_PROBE_ALIAS)) {
                ks.deleteEntry(HARDWARE_PROBE_ALIAS);
            }
        } catch (Exception e) {
            Log.w(LOG_TAG, "failed to delete hardware keystore availability probe alias", e);
        }
    }

    private GeneratedKey generateHardwareKeyPair(String alias, byte[] attestationChallenge) throws Exception {
        if (Build.VERSION.SDK_INT >= Build.VERSION_CODES.P
                && getContext().getPackageManager().hasSystemFeature(PackageManager.FEATURE_STRONGBOX_KEYSTORE)) {
            try {
                KeyPair kp = generateKeyPairWithOptions(alias, attestationChallenge, true, true);
                String level = verifyHardwareKeyLevel(kp.getPrivate(), true);
                return new GeneratedKey(kp, level);
            } catch (ProviderException ignored) {
                // Includes StrongBoxUnavailableException (a ProviderException subclass);
                // fall back to TEE when StrongBox rejects generation or attestation.
                deleteAliasQuietly(alias);
            }
        }
        KeyPair kp;
        try {
            kp = generateKeyPairWithOptions(alias, attestationChallenge, false, true);
        } catch (ProviderException ignored) {
            // Some devices without hardware attestation keys reject setAttestationChallenge;
            // retry TEE generation without the attestation challenge while still
            // verifying hardware backing via KeyInfo below.
            deleteAliasQuietly(alias);
            kp = generateKeyPairWithOptions(alias, null, false, false);
        }
        String level = verifyHardwareKeyLevel(kp.getPrivate(), false);
        return new GeneratedKey(kp, level);
    }

    private String verifyHardwareKeyLevel(PrivateKey privateKey, boolean requestedStrongBox) throws Exception {
        KeyFactory kf = KeyFactory.getInstance(KeyProperties.KEY_ALGORITHM_EC, ANDROID_KEYSTORE);
        KeyInfo keyInfo = kf.getKeySpec(privateKey, KeyInfo.class);
        if (Build.VERSION.SDK_INT >= Build.VERSION_CODES.S) {
            int securityLevel = keyInfo.getSecurityLevel();
            if (securityLevel == KeyProperties.SECURITY_LEVEL_STRONGBOX) {
                return "strongbox";
            }
            if (securityLevel == KeyProperties.SECURITY_LEVEL_TRUSTED_ENVIRONMENT) {
                return "tee";
            }
            throw new HardwareKeyUnavailableException(
                    "hardware-backed Android Keystore (StrongBox or TEE) is required for biometric step-up keys"
            );
        }
        if (!keyInfo.isInsideSecureHardware()) {
            throw new HardwareKeyUnavailableException(
                    "hardware-backed Android Keystore is required for biometric step-up keys"
            );
        }
        return requestedStrongBox ? "strongbox" : "tee";
    }

    private KeyPair generateKeyPairWithOptions(
            String alias,
            byte[] attestationChallenge,
            boolean strongBox,
            boolean withAttestation
    ) throws Exception {
        KeyPairGenerator kpg = KeyPairGenerator.getInstance(KeyProperties.KEY_ALGORITHM_EC, ANDROID_KEYSTORE);
        KeyGenParameterSpec.Builder spec = new KeyGenParameterSpec.Builder(alias, KeyProperties.PURPOSE_SIGN)
                .setAlgorithmParameterSpec(new ECGenParameterSpec("secp256r1"))
                .setDigests(KeyProperties.DIGEST_SHA256)
                .setUserAuthenticationRequired(true);
        if (Build.VERSION.SDK_INT >= Build.VERSION_CODES.R) {
            spec.setUserAuthenticationParameters(
                    0,
                    KeyProperties.AUTH_BIOMETRIC_STRONG | KeyProperties.AUTH_DEVICE_CREDENTIAL
            );
        } else {
            spec.setUserAuthenticationValidityDurationSeconds(-1);
            spec.setInvalidatedByBiometricEnrollment(true);
        }
        if (strongBox && Build.VERSION.SDK_INT >= Build.VERSION_CODES.P) {
            spec.setIsStrongBoxBacked(true);
        }
        if (withAttestation && attestationChallenge != null && attestationChallenge.length > 0) {
            spec.setAttestationChallenge(attestationChallenge);
        }
        kpg.initialize(spec.build());
        return kpg.generateKeyPair();
    }

    private static int allowedAuthenticators() {
        if (Build.VERSION.SDK_INT >= Build.VERSION_CODES.R) {
            return BiometricManager.Authenticators.BIOMETRIC_STRONG
                    | BiometricManager.Authenticators.DEVICE_CREDENTIAL;
        }
        return BiometricManager.Authenticators.BIOMETRIC_STRONG;
    }

    private static String availabilityReason(int authStatus) {
        switch (authStatus) {
            case BiometricManager.BIOMETRIC_SUCCESS:
                return "ok";
            case BiometricManager.BIOMETRIC_ERROR_NO_HARDWARE:
                return "no_hardware";
            case BiometricManager.BIOMETRIC_ERROR_HW_UNAVAILABLE:
                return "hw_unavailable";
            case BiometricManager.BIOMETRIC_ERROR_NONE_ENROLLED:
                return "none_enrolled";
            case BiometricManager.BIOMETRIC_ERROR_SECURITY_UPDATE_REQUIRED:
                return "security_update_required";
            default:
                return "unavailable";
        }
    }

    private static String mapPromptErrorCode(int errorCode) {
        switch (errorCode) {
            case BiometricPrompt.ERROR_USER_CANCELED:
            case BiometricPrompt.ERROR_NEGATIVE_BUTTON:
            case BiometricPrompt.ERROR_CANCELED:
                return ERR_CANCELLED;
            case BiometricPrompt.ERROR_LOCKOUT:
            case BiometricPrompt.ERROR_LOCKOUT_PERMANENT:
                return ERR_LOCKOUT;
            case BiometricPrompt.ERROR_HW_NOT_PRESENT:
            case BiometricPrompt.ERROR_HW_UNAVAILABLE:
            case BiometricPrompt.ERROR_NO_BIOMETRICS:
            case BiometricPrompt.ERROR_NO_DEVICE_CREDENTIAL:
                return ERR_UNAVAILABLE;
            default:
                return ERR_FAILED;
        }
    }

    private SharedPreferences prefs() {
        return getContext().getSharedPreferences(PREFS_NAME, Context.MODE_PRIVATE);
    }

    private String getActiveCandidateId(String logicalAlias) {
        return prefs().getString(PREF_ACTIVE_PREFIX + BiometricKeyCodec.keystoreAlias(logicalAlias), null);
    }

    private boolean clearActiveCandidateIdDurable(String logicalAlias) {
        return prefs().edit()
                .remove(PREF_ACTIVE_PREFIX + BiometricKeyCodec.keystoreAlias(logicalAlias))
                .commit();
    }

    private Set<String> getPendingEntries(String logicalAlias) {
        Set<String> stored = prefs().getStringSet(
                PREF_PENDING_SET_PREFIX + BiometricKeyCodec.keystoreAlias(logicalAlias),
                Collections.emptySet()
        );
        return stored == null ? Collections.emptySet() : new HashSet<>(stored);
    }

    private boolean commitPendingEntries(String logicalAlias, Set<String> entries) {
        String key = PREF_PENDING_SET_PREFIX + BiometricKeyCodec.keystoreAlias(logicalAlias);
        SharedPreferences.Editor editor = prefs().edit();
        if (entries.isEmpty()) {
            editor.remove(key);
        } else {
            editor.putStringSet(key, new HashSet<>(entries));
        }
        return editor.commit();
    }

    private boolean addPendingCandidateDurable(String logicalAlias, String candidateId, long createdAtMs, String ceremonyId) {
        Set<String> next = getPendingEntries(logicalAlias);
        next.add(BiometricKeyCodec.encodePendingEntry(candidateId, createdAtMs, ceremonyId));
        return commitPendingEntries(logicalAlias, next);
    }

    private boolean removePendingCandidateDurable(String logicalAlias, String candidateId) {
        Set<String> next = new HashSet<>();
        for (String entry : getPendingEntries(logicalAlias)) {
            BiometricKeyCodec.PendingEntry parsed = BiometricKeyCodec.parsePendingEntry(entry);
            if (parsed != null && !parsed.candidateId.equals(candidateId)) {
                next.add(entry);
            }
        }
        return commitPendingEntries(logicalAlias, next);
    }

    private boolean promoteActiveCandidateDurable(String logicalAlias, String candidateId) {
        String base = BiometricKeyCodec.keystoreAlias(logicalAlias);
        Set<String> nextPending = new HashSet<>();
        for (String entry : getPendingEntries(logicalAlias)) {
            BiometricKeyCodec.PendingEntry parsed = BiometricKeyCodec.parsePendingEntry(entry);
            if (parsed != null && !parsed.candidateId.equals(candidateId)) {
                nextPending.add(entry);
            }
        }
        SharedPreferences.Editor editor = prefs().edit()
                .putString(PREF_ACTIVE_PREFIX + base, candidateId);
        if (nextPending.isEmpty()) {
            editor.remove(PREF_PENDING_SET_PREFIX + base);
        } else {
            editor.putStringSet(PREF_PENDING_SET_PREFIX + base, nextPending);
        }
        return editor.commit();
    }

    private boolean clearAllSlotsDurable(String logicalAlias) {
        String base = BiometricKeyCodec.keystoreAlias(logicalAlias);
        return prefs().edit()
                .remove(PREF_ACTIVE_PREFIX + base)
                .remove(PREF_PENDING_SET_PREFIX + base)
                .commit();
    }

    private String resolveActiveKeystoreAlias(String logicalAlias, KeyStore ks) throws Exception {
        String activeId = getActiveCandidateId(logicalAlias);
        if (activeId != null && !activeId.isEmpty()) {
            try {
                String staged = BiometricKeyCodec.candidateKeystoreAlias(logicalAlias, activeId);
                if (ks.containsAlias(staged)) {
                    return staged;
                }
            } catch (IllegalArgumentException ignored) {
            }
        }
        String legacy = BiometricKeyCodec.keystoreAlias(logicalAlias);
        return ks.containsAlias(legacy) ? legacy : null;
    }

    private static ECPublicKey readEcPublicKey(KeyStore ks, String alias) throws Exception {
        if (!ks.containsAlias(alias)) {
            return null;
        }
        java.security.cert.Certificate cert = ks.getCertificate(alias);
        PublicKey pub = cert != null ? cert.getPublicKey() : null;
        return pub instanceof ECPublicKey ? (ECPublicKey) pub : null;
    }

    private void deleteCandidateQuietly(String logicalAlias, String candidateId) {
        try {
            deleteAliasQuietly(BiometricKeyCodec.candidateKeystoreAlias(logicalAlias, candidateId));
        } catch (IllegalArgumentException ignored) {
        }
    }

    private String randomHex(int numBytes) {
        byte[] bytes = new byte[numBytes];
        secureRandom.nextBytes(bytes);
        StringBuilder sb = new StringBuilder(numBytes * 2);
        for (byte b : bytes) {
            sb.append(String.format("%02x", b & 0xff));
        }
        return sb.toString();
    }

    private static KeyStore loadKeyStore() throws Exception {
        KeyStore ks = KeyStore.getInstance(ANDROID_KEYSTORE);
        ks.load(null);
        return ks;
    }

    private void cleanupStagedCandidate(String logicalAlias, String candidateId, String candidateAlias) {
        synchronized (slotLock) {
            try {
                KeyStore ks = loadKeyStore();
                if (ks.containsAlias(candidateAlias)) {
                    ks.deleteEntry(candidateAlias);
                }
                if (!removePendingCandidateDurable(logicalAlias, candidateId)) {
                    Log.w(LOG_TAG, "failed to clear staged biometric key metadata for candidate " + candidateId);
                }
            } catch (Exception e) {
                // Keep the pending journal entry intact when Keystore deletion
                // fails so a future sync can retry discarding the alias.
                Log.w(LOG_TAG, "failed to delete staged biometric key alias; retaining journal for retry", e);
            }
        }
    }

    private static void deleteAliasQuietly(String alias) {
        try {
            KeyStore ks = loadKeyStore();
            if (ks.containsAlias(alias)) {
                ks.deleteEntry(alias);
            }
        } catch (Exception ignored) {
        }
    }
}
