package dev.agentoverflow.app.push;

import android.security.keystore.KeyGenParameterSpec;
import android.security.keystore.KeyProperties;

import java.nio.charset.StandardCharsets;
import java.security.GeneralSecurityException;
import java.security.KeyStore;
import java.security.SecureRandom;
import java.util.Arrays;
import java.util.Base64;

import javax.crypto.Cipher;
import javax.crypto.KeyGenerator;
import javax.crypto.SecretKey;
import javax.crypto.spec.GCMParameterSpec;
import javax.crypto.spec.SecretKeySpec;

/**
 * End-to-end AES-256-GCM push envelope decryption and Android Keystore key
 * wrapping. Wire format matches {@code internal/push/push.go} byte-for-byte:
 * {@code base64url(nonce[12] || ciphertext || tag[16])} with AAD
 * {@code "ao-push-v1:" + grantId}.
 */
final class PushCrypto {

    static final int KEY_BYTES = 32;
    private static final int NONCE_BYTES = 12;
    private static final int GCM_TAG_BITS = 128;
    private static final String AAD_PREFIX = "ao-push-v1:";
    private static final String KEYSTORE_PROVIDER = "AndroidKeyStore";
    private static final String MASTER_KEY_ALIAS = "dev.agentoverflow.app.push.master.v1";

    private static final SecureRandom RANDOM = new SecureRandom();

    private PushCrypto() {}

    /** Generates a fresh 32-byte per-grant AES-256 key. */
    static byte[] generateKey() {
        byte[] key = new byte[KEY_BYTES];
        RANDOM.nextBytes(key);
        return key;
    }

    /** Generates a URL-safe random token with {@code numBytes} of entropy. */
    static String randomToken(int numBytes) {
        byte[] buf = new byte[numBytes];
        RANDOM.nextBytes(buf);
        return Base64.getUrlEncoder().withoutPadding().encodeToString(buf);
    }

    static String encodeKey(byte[] key) {
        return Base64.getUrlEncoder().withoutPadding().encodeToString(key);
    }

    static byte[] decodeKey(String encoded) {
        return Base64.getUrlDecoder().decode(encoded);
    }

    /**
     * Encrypts plaintext JSON with AES-256-GCM using grant-bound AAD. Used by
     * JVM tests and local verification; production hosts encrypt in Go.
     */
    static String encryptEnvelope(String grantId, byte[] encKey, String plaintextJson)
            throws GeneralSecurityException {
        if (encKey == null || encKey.length != KEY_BYTES) {
            throw new IllegalArgumentException("push key must be 32 bytes");
        }
        byte[] nonce = new byte[NONCE_BYTES];
        RANDOM.nextBytes(nonce);
        Cipher cipher = Cipher.getInstance("AES/GCM/NoPadding");
        cipher.init(Cipher.ENCRYPT_MODE, new SecretKeySpec(encKey, "AES"), new GCMParameterSpec(GCM_TAG_BITS, nonce));
        cipher.updateAAD((AAD_PREFIX + grantId).getBytes(StandardCharsets.UTF_8));
        byte[] sealed = cipher.doFinal(plaintextJson.getBytes(StandardCharsets.UTF_8));
        byte[] combined = new byte[NONCE_BYTES + sealed.length];
        System.arraycopy(nonce, 0, combined, 0, NONCE_BYTES);
        System.arraycopy(sealed, 0, combined, NONCE_BYTES, sealed.length);
        return Base64.getUrlEncoder().withoutPadding().encodeToString(combined);
    }

    /**
     * Authenticates and decrypts one base64url AES-256-GCM push envelope
     * produced by {@code internal/push.EncryptEnvelope}.
     */
    static String decryptEnvelope(String grantId, byte[] encKey, String payloadB64Url)
            throws GeneralSecurityException {
        if (grantId == null || grantId.isEmpty()) {
            throw new IllegalArgumentException("grantId is required");
        }
        if (encKey == null || encKey.length != KEY_BYTES) {
            throw new IllegalArgumentException("push key must be 32 bytes");
        }
        if (payloadB64Url == null || payloadB64Url.isEmpty()) {
            throw new IllegalArgumentException("payload is required");
        }
        byte[] raw = Base64.getUrlDecoder().decode(payloadB64Url);
        if (raw.length < NONCE_BYTES + (GCM_TAG_BITS / 8)) {
            throw new GeneralSecurityException("push payload truncated");
        }
        byte[] nonce = Arrays.copyOfRange(raw, 0, NONCE_BYTES);
        byte[] ciphertext = Arrays.copyOfRange(raw, NONCE_BYTES, raw.length);
        Cipher cipher = Cipher.getInstance("AES/GCM/NoPadding");
        cipher.init(Cipher.DECRYPT_MODE, new SecretKeySpec(encKey, "AES"), new GCMParameterSpec(GCM_TAG_BITS, nonce));
        cipher.updateAAD((AAD_PREFIX + grantId).getBytes(StandardCharsets.UTF_8));
        byte[] plain = cipher.doFinal(ciphertext);
        return new String(plain, StandardCharsets.UTF_8);
    }

    /**
     * Wraps and unwraps per-grant AES keys at rest so plaintext key bytes are
     * never written to SharedPreferences. Abstracted so JVM tests can supply a
     * software wrapper without AndroidKeyStore.
     */
    interface KeyWrapper {
        String wrap(byte[] rawKey) throws GeneralSecurityException;

        byte[] unwrap(String wrapped) throws GeneralSecurityException;
    }

    /**
     * Hardware-backed Android Keystore wrapper. Does NOT require interactive
     * biometric auth so {@link PushMessagingService} can decrypt background
     * notifications while the phone is locked.
     */
    static final class AndroidKeystoreWrapper implements KeyWrapper {
        @Override
        public String wrap(byte[] rawKey) throws GeneralSecurityException {
            SecretKey master = getOrCreateMasterKey();
            Cipher cipher = Cipher.getInstance("AES/GCM/NoPadding");
            cipher.init(Cipher.ENCRYPT_MODE, master);
            byte[] iv = cipher.getIV();
            byte[] sealed = cipher.doFinal(rawKey);
            byte[] combined = new byte[1 + iv.length + sealed.length];
            combined[0] = (byte) iv.length;
            System.arraycopy(iv, 0, combined, 1, iv.length);
            System.arraycopy(sealed, 0, combined, 1 + iv.length, sealed.length);
            return Base64.getUrlEncoder().withoutPadding().encodeToString(combined);
        }

        @Override
        public byte[] unwrap(String wrapped) throws GeneralSecurityException {
            byte[] combined = Base64.getUrlDecoder().decode(wrapped);
            if (combined.length < 2) {
                throw new GeneralSecurityException("wrapped key truncated");
            }
            int ivLen = combined[0] & 0xff;
            if (combined.length < 1 + ivLen + (GCM_TAG_BITS / 8)) {
                throw new GeneralSecurityException("wrapped key malformed");
            }
            byte[] iv = Arrays.copyOfRange(combined, 1, 1 + ivLen);
            byte[] sealed = Arrays.copyOfRange(combined, 1 + ivLen, combined.length);
            SecretKey master = getExistingMasterKey();
            Cipher cipher = Cipher.getInstance("AES/GCM/NoPadding");
            cipher.init(Cipher.DECRYPT_MODE, master, new GCMParameterSpec(GCM_TAG_BITS, iv));
            return cipher.doFinal(sealed);
        }

        private static SecretKey getExistingMasterKey() throws GeneralSecurityException {
            try {
                KeyStore ks = KeyStore.getInstance(KEYSTORE_PROVIDER);
                ks.load(null);
                KeyStore.Entry entry = ks.getEntry(MASTER_KEY_ALIAS, null);
                if (entry instanceof KeyStore.SecretKeyEntry) {
                    return ((KeyStore.SecretKeyEntry) entry).getSecretKey();
                }
                throw new GeneralSecurityException("push master key missing");
            } catch (java.io.IOException e) {
                throw new GeneralSecurityException("load AndroidKeyStore", e);
            }
        }

        private static synchronized SecretKey getOrCreateMasterKey() throws GeneralSecurityException {
            try {
                KeyStore ks = KeyStore.getInstance(KEYSTORE_PROVIDER);
                ks.load(null);
                KeyStore.Entry entry = ks.getEntry(MASTER_KEY_ALIAS, null);
                if (entry instanceof KeyStore.SecretKeyEntry) {
                    return ((KeyStore.SecretKeyEntry) entry).getSecretKey();
                }
                KeyGenerator gen = KeyGenerator.getInstance(KeyProperties.KEY_ALGORITHM_AES, KEYSTORE_PROVIDER);
                gen.init(new KeyGenParameterSpec.Builder(
                        MASTER_KEY_ALIAS,
                        KeyProperties.PURPOSE_ENCRYPT | KeyProperties.PURPOSE_DECRYPT)
                        .setBlockModes(KeyProperties.BLOCK_MODE_GCM)
                        .setEncryptionPaddings(KeyProperties.ENCRYPTION_PADDING_NONE)
                        .setKeySize(256)
                        .setUserAuthenticationRequired(false)
                        .build());
                return gen.generateKey();
            } catch (java.io.IOException e) {
                throw new GeneralSecurityException("load AndroidKeyStore", e);
            }
        }
    }
}
