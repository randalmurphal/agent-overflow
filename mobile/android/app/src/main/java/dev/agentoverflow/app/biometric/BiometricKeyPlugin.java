package dev.agentoverflow.app.biometric;

import android.content.Context;
import android.content.pm.PackageManager;
import android.os.Build;
import android.security.keystore.KeyGenParameterSpec;
import android.security.keystore.KeyPermanentlyInvalidatedException;
import android.security.keystore.KeyProperties;

import androidx.annotation.NonNull;
import androidx.biometric.BiometricManager;
import androidx.biometric.BiometricPrompt;
import androidx.core.content.ContextCompat;
import androidx.fragment.app.FragmentActivity;

import com.getcapacitor.JSObject;
import com.getcapacitor.Plugin;
import com.getcapacitor.PluginCall;
import com.getcapacitor.PluginMethod;
import com.getcapacitor.annotation.CapacitorPlugin;

import java.security.KeyPair;
import java.security.KeyPairGenerator;
import java.security.KeyStore;
import java.security.PrivateKey;
import java.security.ProviderException;
import java.security.PublicKey;
import java.security.Signature;
import java.security.interfaces.ECPublicKey;
import java.security.spec.ECGenParameterSpec;

/**
 * Hardware-backed, biometric-gated EC P-256 step-up signing key plugin.
 *
 * <p>Each paired backend receives an independent Android Keystore key
 * ({@code secp256r1}, StrongBox-backed with TEE fallback) whose private key
 * cannot sign without an explicit, per-use {@link BiometricPrompt}
 * {@link BiometricPrompt.CryptoObject} unlock:
 * <ul>
 *   <li>API 30+: {@code AUTH_BIOMETRIC_STRONG | AUTH_DEVICE_CREDENTIAL} with
 *       timeout {@code 0} (every signature requires fresh user verification).</li>
 *   <li>API 26-29: validity duration {@code -1} gated by
 *       {@code BIOMETRIC_STRONG} {@code CryptoObject}.</li>
 * </ul>
 *
 * <p>Ordinary WebView device-key signing and the offline {@code LockScreen}
 * remain completely separate from this plugin.
 */
@CapacitorPlugin(name = "BiometricKey")
public class BiometricKeyPlugin extends Plugin {

    private static final String ANDROID_KEYSTORE = "AndroidKeyStore";
    private static final String SIGNATURE_ALGORITHM = "SHA256withECDSA";

    private static final String ERR_UNAVAILABLE = "unavailable";
    private static final String ERR_IN_PROGRESS = "in_progress";
    private static final String ERR_CANCELLED = "cancelled";
    private static final String ERR_LOCKOUT = "lockout";
    private static final String ERR_KEY_INVALIDATED = "key_invalidated";
    private static final String ERR_KEY_MISSING = "key_missing";
    private static final String ERR_FAILED = "failed";

    private final BiometricKeyCodec.PromptGate promptGate = new BiometricKeyCodec.PromptGate();

    @PluginMethod
    public void isAvailable(PluginCall call) {
        Context context = getContext();
        int authStatus = BiometricManager.from(context).canAuthenticate(allowedAuthenticators());
        boolean available = authStatus == BiometricManager.BIOMETRIC_SUCCESS;
        boolean strongBox = Build.VERSION.SDK_INT >= Build.VERSION_CODES.P
                && context.getPackageManager().hasSystemFeature(PackageManager.FEATURE_STRONGBOX_KEYSTORE);

        JSObject ret = new JSObject();
        ret.put("available", available);
        ret.put("strongBoxSupported", strongBox);
        ret.put("reason", availabilityReason(authStatus));
        call.resolve(ret);
    }

    @PluginMethod
    public void hasKey(PluginCall call) {
        String alias = BiometricKeyCodec.keystoreAlias(call.getString("alias", ""));
        try {
            KeyStore ks = loadKeyStore();
            if (!ks.containsAlias(alias)) {
                JSObject ret = new JSObject();
                ret.put("exists", false);
                call.resolve(ret);
                return;
            }
            java.security.cert.Certificate cert = ks.getCertificate(alias);
            PublicKey pub = cert != null ? cert.getPublicKey() : null;
            if (!(pub instanceof ECPublicKey)) {
                JSObject ret = new JSObject();
                ret.put("exists", false);
                call.resolve(ret);
                return;
            }
            JSObject ret = new JSObject();
            ret.put("exists", true);
            ret.put("publicKeyJwk", BiometricKeyCodec.ecPublicKeyToJwkJson((ECPublicKey) pub));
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
        String alias = BiometricKeyCodec.keystoreAlias(call.getString("alias", ""));
        String challengeB64 = call.getString("challenge", "");
        String title = call.getString("title", "Confirm sensitive action");
        String subtitle = call.getString("subtitle", "Enable hardware-backed biometric confirmation");

        byte[] challengeBytes;
        try {
            challengeBytes = BiometricKeyCodec.decodeBase64Url(challengeB64);
        } catch (IllegalArgumentException e) {
            promptGate.release();
            call.reject("invalid enrollment challenge", ERR_FAILED, e);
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
        if (activity == null || activity.isFinishing()) {
            promptGate.release();
            call.reject("activity unavailable for biometric prompt", ERR_UNAVAILABLE);
            return;
        }

        GeneratedKey generated;
        Signature signature;
        try {
            generated = generateKeyPair(alias, challengeBytes);
            signature = Signature.getInstance(SIGNATURE_ALGORITHM);
            signature.initSign(generated.keyPair.getPrivate());
        } catch (Exception e) {
            deleteAliasQuietly(alias);
            promptGate.release();
            call.reject("failed to generate hardware step-up key: " + e.getMessage(), ERR_FAILED, e);
            return;
        }

        String publicKeyJwk;
        try {
            publicKeyJwk = BiometricKeyCodec.ecPublicKeyToJwkJson((ECPublicKey) generated.keyPair.getPublic());
        } catch (Exception e) {
            deleteAliasQuietly(alias);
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
                    ret.put("publicKeyJwk", publicKeyJwk);
                    ret.put("signature", BiometricKeyCodec.encodeBase64Url(rawSig));
                    ret.put("keyLevel", generated.keyLevel);
                    call.resolve(ret);
                } catch (Exception e) {
                    deleteAliasQuietly(alias);
                    call.reject("failed to sign enrollment challenge: " + e.getMessage(), ERR_FAILED, e);
                } finally {
                    promptGate.release();
                }
            }

            @Override
            public void onError(String code, String message) {
                // Remove the freshly generated key so an abandoned enrollment
                // never leaves an unconfirmed key behind in Keystore.
                deleteAliasQuietly(alias);
                promptGate.release();
                call.reject(message, code);
            }
        });
    }

    @PluginMethod
    public void signChallenge(PluginCall call) {
        if (!promptGate.tryAcquire()) {
            call.reject("another biometric confirmation is already in progress", ERR_IN_PROGRESS);
            return;
        }
        String alias = BiometricKeyCodec.keystoreAlias(call.getString("alias", ""));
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
        if (activity == null || activity.isFinishing()) {
            promptGate.release();
            call.reject("activity unavailable for biometric prompt", ERR_UNAVAILABLE);
            return;
        }

        Signature signature;
        try {
            KeyStore ks = loadKeyStore();
            if (!ks.containsAlias(alias)) {
                promptGate.release();
                call.reject("no hardware step-up key enrolled for this computer", ERR_KEY_MISSING);
                return;
            }
            PrivateKey privateKey = (PrivateKey) ks.getKey(alias, null);
            if (privateKey == null) {
                promptGate.release();
                call.reject("no hardware step-up key enrolled for this computer", ERR_KEY_MISSING);
                return;
            }
            signature = Signature.getInstance(SIGNATURE_ALGORITHM);
            signature.initSign(privateKey);
        } catch (KeyPermanentlyInvalidatedException e) {
            deleteAliasQuietly(alias);
            promptGate.release();
            call.reject("hardware step-up key was invalidated by biometric enrollment change", ERR_KEY_INVALIDATED, e);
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
        String alias = BiometricKeyCodec.keystoreAlias(call.getString("alias", ""));
        try {
            KeyStore ks = loadKeyStore();
            boolean existed = ks.containsAlias(alias);
            if (existed) {
                ks.deleteEntry(alias);
            }
            JSObject ret = new JSObject();
            ret.put("deleted", existed);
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
        activity.runOnUiThread(() -> {
            try {
                BiometricPrompt.PromptInfo.Builder info = new BiometricPrompt.PromptInfo.Builder()
                        .setTitle(title)
                        .setSubtitle(subtitle)
                        .setAllowedAuthenticators(allowedAuthenticators());
                if (Build.VERSION.SDK_INT < Build.VERSION_CODES.R) {
                    info.setNegativeButtonText("Cancel");
                }
                BiometricPrompt prompt = new BiometricPrompt(
                        activity,
                        ContextCompat.getMainExecutor(activity),
                        new BiometricPrompt.AuthenticationCallback() {
                            @Override
                            public void onAuthenticationSucceeded(
                                    @NonNull BiometricPrompt.AuthenticationResult result
                            ) {
                                BiometricPrompt.CryptoObject crypto = result.getCryptoObject();
                                Signature authed = crypto != null ? crypto.getSignature() : null;
                                if (authed == null) {
                                    callback.onError(ERR_FAILED, "authenticated CryptoObject missing signature");
                                    return;
                                }
                                callback.onSigned(authed);
                            }

                            @Override
                            public void onAuthenticationError(int errorCode, @NonNull CharSequence errString) {
                                callback.onError(mapPromptErrorCode(errorCode), errString.toString());
                            }
                        }
                );
                prompt.authenticate(info.build(), new BiometricPrompt.CryptoObject(signature));
            } catch (Exception e) {
                callback.onError(ERR_FAILED, "failed to display biometric prompt: " + e.getMessage());
            }
        });
    }

    private static final class GeneratedKey {
        final KeyPair keyPair;
        final String keyLevel;

        GeneratedKey(KeyPair keyPair, String keyLevel) {
            this.keyPair = keyPair;
            this.keyLevel = keyLevel;
        }
    }

    private GeneratedKey generateKeyPair(String alias, byte[] attestationChallenge) throws Exception {
        if (Build.VERSION.SDK_INT >= Build.VERSION_CODES.P
                && getContext().getPackageManager().hasSystemFeature(PackageManager.FEATURE_STRONGBOX_KEYSTORE)) {
            try {
                KeyPair kp = generateKeyPairWithOptions(alias, attestationChallenge, true, true);
                return new GeneratedKey(kp, "strongbox");
            } catch (ProviderException ignored) {
                // Includes StrongBoxUnavailableException (a ProviderException subclass);
                // fall back to TEE when StrongBox rejects generation or attestation.
            }
        }
        try {
            KeyPair kp = generateKeyPairWithOptions(alias, attestationChallenge, false, true);
            return new GeneratedKey(kp, "tee");
        } catch (ProviderException ignored) {
            // Some devices without hardware attestation keys reject setAttestationChallenge;
            // retry TEE generation without the attestation challenge while keeping
            // hardware-backed user-authentication gating intact.
            KeyPair kp = generateKeyPairWithOptions(alias, null, false, false);
            return new GeneratedKey(kp, "tee");
        }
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
                .setUserAuthenticationRequired(true)
                .setInvalidatedByBiometricEnrollment(true);
        if (Build.VERSION.SDK_INT >= Build.VERSION_CODES.R) {
            spec.setUserAuthenticationParameters(
                    0,
                    KeyProperties.AUTH_BIOMETRIC_STRONG | KeyProperties.AUTH_DEVICE_CREDENTIAL
            );
        } else {
            spec.setUserAuthenticationValidityDurationSeconds(-1);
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

    private static String availabilityReason(int status) {
        switch (status) {
            case BiometricManager.BIOMETRIC_SUCCESS:
                return "ready";
            case BiometricManager.BIOMETRIC_ERROR_NONE_ENROLLED:
                return "none_enrolled";
            case BiometricManager.BIOMETRIC_ERROR_NO_HARDWARE:
                return "no_hardware";
            case BiometricManager.BIOMETRIC_ERROR_HW_UNAVAILABLE:
                return "hw_unavailable";
            case BiometricManager.BIOMETRIC_ERROR_SECURITY_UPDATE_REQUIRED:
                return "security_update_required";
            default:
                return "unavailable";
        }
    }

    private static KeyStore loadKeyStore() throws Exception {
        KeyStore ks = KeyStore.getInstance(ANDROID_KEYSTORE);
        ks.load(null);
        return ks;
    }

    private static void deleteAliasQuietly(String alias) {
        try {
            KeyStore ks = loadKeyStore();
            if (ks.containsAlias(alias)) {
                ks.deleteEntry(alias);
            }
        } catch (Exception ignored) {
            // Cleanup failure during error recovery must not mask the original rejection.
        }
    }
}
