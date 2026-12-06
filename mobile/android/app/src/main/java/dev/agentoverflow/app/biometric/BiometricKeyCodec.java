package dev.agentoverflow.app.biometric;

import java.math.BigInteger;
import java.nio.charset.StandardCharsets;
import java.security.MessageDigest;
import java.security.NoSuchAlgorithmException;
import java.security.interfaces.ECPublicKey;
import java.security.spec.ECPoint;
import java.util.Arrays;
import java.util.Base64;
import java.util.concurrent.atomic.AtomicBoolean;

/**
 * Pure JVM-testable codec and gate helpers for {@link BiometricKeyPlugin}.
 *
 * <p>Android Keystore {@code SHA256withECDSA} produces ASN.1 DER signatures,
 * while Agent Overflow's backend verifies fixed-width 64-byte raw {@code r||s}
 * P-256 signatures and canonical RFC 7638 JWK public keys. Keeping the encoding,
 * alias derivation, thumbprint hashing, and single-prompt gate free of Android
 * runtime calls allows full JVM unit test coverage under {@code testDebugUnitTest}.
 */
public final class BiometricKeyCodec {

    static final int P256_COORD_BYTES = 32;
    static final int RAW_SIG_BYTES = 2 * P256_COORD_BYTES;
    private static final String ALIAS_PREFIX = "ao_stepup_";

    private BiometricKeyCodec() {}

    /**
     * Derives a safe, collision-resistant Android Keystore alias root from an
     * arbitrary backend key (including empty string for HOME_BACKEND).
     */
    public static String keystoreAlias(String backendKey) {
        String normalized = backendKey == null ? "" : backendKey;
        try {
            MessageDigest md = MessageDigest.getInstance("SHA-256");
            byte[] digest = md.digest(("ao-stepup-alias-v1:" + normalized).getBytes(StandardCharsets.UTF_8));
            StringBuilder hex = new StringBuilder(ALIAS_PREFIX.length() + 32);
            hex.append(ALIAS_PREFIX);
            for (int i = 0; i < 16; i++) {
                hex.append(String.format("%02x", digest[i] & 0xff));
            }
            return hex.toString();
        } catch (NoSuchAlgorithmException e) {
            throw new IllegalStateException("SHA-256 unavailable", e);
        }
    }

    public static String candidateAliasPrefix(String backendKey) {
        return keystoreAlias(backendKey) + "_c_";
    }

    /**
     * Derives a staged candidate Android Keystore alias for {@code backendKey}
     * and a lower-case hex {@code candidateId}. Keeps replacement enrollments
     * isolated from the active signing alias until the backend confirms commit.
     */
    public static String candidateKeystoreAlias(String backendKey, String candidateId) {
        if (!isValidCandidateId(candidateId)) {
            throw new IllegalArgumentException("invalid candidateId");
        }
        return candidateAliasPrefix(backendKey) + candidateId;
    }

    /**
     * Extracts the candidateId suffix when {@code alias} is a staged candidate
     * Keystore alias belonging to {@code backendKey}, or returns {@code null}.
     */
    public static String extractCandidateId(String backendKey, String alias) {
        if (alias == null) {
            return null;
        }
        String prefix = candidateAliasPrefix(backendKey);
        if (!alias.startsWith(prefix)) {
            return null;
        }
        String suffix = alias.substring(prefix.length());
        return isValidCandidateId(suffix) ? suffix : null;
    }

    private static boolean isValidCandidateId(String candidateId) {
        if (candidateId == null || candidateId.length() < 16 || candidateId.length() > 64) {
            return false;
        }
        for (int i = 0; i < candidateId.length(); i++) {
            char c = candidateId.charAt(i);
            boolean hex = (c >= '0' && c <= '9') || (c >= 'a' && c <= 'f');
            if (!hex) {
                return false;
            }
        }
        return true;
    }

    public static String encodeBase64Url(byte[] bytes) {
        return Base64.getUrlEncoder().withoutPadding().encodeToString(bytes);
    }

    public static byte[] decodeBase64Url(String raw) {
        if (raw == null || raw.isEmpty()) {
            throw new IllegalArgumentException("empty base64url input");
        }
        return Base64.getUrlDecoder().decode(raw);
    }

    /**
     * Formats an EC P-256 public key as canonical RFC 7638 JWK JSON with
     * lexicographic member ordering ({@code crv}, {@code kty}, {@code x}, {@code y}).
     */
    public static String ecPublicKeyToJwkJson(ECPublicKey pub) {
        if (pub == null) {
            throw new IllegalArgumentException("public key is null");
        }
        if (pub.getParams() == null || pub.getParams().getOrder().bitLength() != 256) {
            throw new IllegalArgumentException("expected P-256 EC public key");
        }
        ECPoint w = pub.getW();
        byte[] x = toFixedUnsigned32(w.getAffineX());
        byte[] y = toFixedUnsigned32(w.getAffineY());
        return "{\"crv\":\"P-256\",\"kty\":\"EC\",\"x\":\""
                + encodeBase64Url(x)
                + "\",\"y\":\""
                + encodeBase64Url(y)
                + "\"}";
    }

    /**
     * Computes the RFC 7638 SHA-256 JWK thumbprint (unpadded base64url) matching
     * Go's {@code identity.jwkThumbprint}.
     */
    public static String jwkThumbprint(ECPublicKey pub) {
        String canonical = ecPublicKeyToJwkJson(pub);
        try {
            MessageDigest md = MessageDigest.getInstance("SHA-256");
            return encodeBase64Url(md.digest(canonical.getBytes(StandardCharsets.UTF_8)));
        } catch (NoSuchAlgorithmException e) {
            throw new IllegalStateException("SHA-256 unavailable", e);
        }
    }

    static byte[] toFixedUnsigned32(BigInteger value) {
        if (value == null || value.signum() < 0) {
            throw new IllegalArgumentException("coordinate must be non-negative");
        }
        byte[] raw = value.toByteArray();
        int offset = 0;
        int length = raw.length;
        while (length > 1 && raw[offset] == 0) {
            offset++;
            length--;
        }
        if (length > P256_COORD_BYTES) {
            throw new IllegalArgumentException("coordinate exceeds 32 bytes: " + length);
        }
        byte[] out = new byte[P256_COORD_BYTES];
        System.arraycopy(raw, offset, out, P256_COORD_BYTES - length, length);
        return out;
    }

    /**
     * Converts a strict ASN.1 DER encoded ECDSA P-256 signature
     * ({@code SEQUENCE { INTEGER r, INTEGER s }}) into a 64-byte raw {@code r||s}
     * signature. Rejects BER long-form short lengths, redundant leading zero
     * bytes, negative integers, or trailing bytes.
     */
    public static byte[] derToRaw64(byte[] der) {
        if (der == null || der.length < 8) {
            throw new IllegalArgumentException("DER signature too short");
        }
        int pos = 0;
        if (der[pos++] != 0x30) {
            throw new IllegalArgumentException("DER signature missing SEQUENCE tag");
        }
        int seqLen = der[pos++] & 0xff;
        // For P-256 ECDSA, r and s are at most 33 bytes each, so the SEQUENCE
        // content length is at most 70 (< 0x80) and must use DER short form.
        if ((seqLen & 0x80) != 0) {
            throw new IllegalArgumentException("non-canonical DER SEQUENCE length encoding");
        }
        if (pos + seqLen != der.length) {
            throw new IllegalArgumentException("DER SEQUENCE length mismatch");
        }

        byte[] r = readDerUnsignedInt32(der, pos);
        pos += 2 + (der[pos + 1] & 0xff);
        byte[] s = readDerUnsignedInt32(der, pos);
        pos += 2 + (der[pos + 1] & 0xff);
        if (pos != der.length) {
            throw new IllegalArgumentException("trailing bytes in DER signature");
        }

        byte[] raw = new byte[RAW_SIG_BYTES];
        System.arraycopy(r, 0, raw, 0, P256_COORD_BYTES);
        System.arraycopy(s, 0, raw, P256_COORD_BYTES, P256_COORD_BYTES);
        return raw;
    }

    private static byte[] readDerUnsignedInt32(byte[] der, int pos) {
        if (pos + 2 > der.length || der[pos] != 0x02) {
            throw new IllegalArgumentException("DER signature missing INTEGER tag");
        }
        int len = der[pos + 1] & 0xff;
        if ((len & 0x80) != 0 || len == 0 || pos + 2 + len > der.length) {
            throw new IllegalArgumentException("invalid DER INTEGER length");
        }
        int start = pos + 2;
        if ((der[start] & 0x80) != 0) {
            throw new IllegalArgumentException("DER INTEGER must be non-negative");
        }
        if (len > 1 && der[start] == 0x00 && (der[start + 1] & 0x80) == 0) {
            throw new IllegalArgumentException("non-canonical leading zero in DER INTEGER");
        }
        int trimmedStart = start;
        int trimmedLen = len;
        if (trimmedLen > 1 && der[trimmedStart] == 0x00) {
            trimmedStart++;
            trimmedLen--;
        }
        if (trimmedLen > P256_COORD_BYTES) {
            throw new IllegalArgumentException("DER INTEGER exceeds 32 bytes: " + trimmedLen);
        }
        byte[] out = new byte[P256_COORD_BYTES];
        System.arraycopy(der, trimmedStart, out, P256_COORD_BYTES - trimmedLen, trimmedLen);
        return out;
    }

    /**
     * Converts a 64-byte raw {@code r||s} P-256 signature back to ASN.1 DER.
     * Used in unit tests to verify round-trip signatures with standard JCA.
     */
    public static byte[] raw64ToDer(byte[] raw64) {
        if (raw64 == null || raw64.length != RAW_SIG_BYTES) {
            throw new IllegalArgumentException("raw signature must be 64 bytes");
        }
        byte[] r = toDerIntBytes(Arrays.copyOfRange(raw64, 0, P256_COORD_BYTES));
        byte[] s = toDerIntBytes(Arrays.copyOfRange(raw64, P256_COORD_BYTES, RAW_SIG_BYTES));
        int total = 2 + r.length + 2 + s.length;
        byte[] der = new byte[2 + total];
        int pos = 0;
        der[pos++] = 0x30;
        der[pos++] = (byte) total;
        der[pos++] = 0x02;
        der[pos++] = (byte) r.length;
        System.arraycopy(r, 0, der, pos, r.length);
        pos += r.length;
        der[pos++] = 0x02;
        der[pos++] = (byte) s.length;
        System.arraycopy(s, 0, der, pos, s.length);
        return der;
    }

    private static byte[] toDerIntBytes(byte[] unsigned32) {
        int offset = 0;
        while (offset < unsigned32.length - 1 && unsigned32[offset] == 0) {
            offset++;
        }
        boolean padZero = (unsigned32[offset] & 0x80) != 0;
        int len = unsigned32.length - offset + (padZero ? 1 : 0);
        byte[] out = new byte[len];
        System.arraycopy(unsigned32, offset, out, padZero ? 1 : 0, unsigned32.length - offset);
        return out;
    }

    /**
     * Durable pending-candidate metadata stored in {@code SharedPreferences}:
     * {@code <candidateId>:<createdAtMs>[:<ceremonyId>]}.
     */
    public static final class PendingEntry {
        public final String candidateId;
        public final long createdAtMs;
        public final String ceremonyId;

        public PendingEntry(String candidateId, long createdAtMs, String ceremonyId) {
            this.candidateId = candidateId;
            this.createdAtMs = createdAtMs;
            this.ceremonyId = ceremonyId == null ? "" : ceremonyId;
        }
    }

    public static String encodePendingEntry(String candidateId, long createdAtMs, String ceremonyId) {
        if (candidateId == null || candidateId.isEmpty() || candidateId.indexOf(':') >= 0) {
            throw new IllegalArgumentException("invalid candidateId");
        }
        String cleanCeremony = ceremonyId == null ? "" : ceremonyId.trim();
        for (int i = 0; i < cleanCeremony.length(); i++) {
            char c = cleanCeremony.charAt(i);
            if (c == ':' || c <= 0x20 || c >= 0x7f) {
                throw new IllegalArgumentException("invalid ceremonyId");
            }
        }
        if (cleanCeremony.isEmpty()) {
            return candidateId + ":" + createdAtMs;
        }
        return candidateId + ":" + createdAtMs + ":" + cleanCeremony;
    }

    public static PendingEntry parsePendingEntry(String entry) {
        if (entry == null) return null;
        int first = entry.indexOf(':');
        if (first <= 0 || first >= entry.length() - 1) return null;
        String candidateId = entry.substring(0, first);
        int second = entry.indexOf(':', first + 1);
        String createdStr = second < 0 ? entry.substring(first + 1) : entry.substring(first + 1, second);
        String ceremonyId = second < 0 ? "" : entry.substring(second + 1);
        if (ceremonyId.indexOf(':') >= 0) return null;
        try {
            long createdAtMs = Long.parseLong(createdStr);
            return new PendingEntry(candidateId, createdAtMs, ceremonyId);
        } catch (NumberFormatException e) {
            return null;
        }
    }

    /**
     * Caches hardware-backed Keystore availability: checks for an existing
     * hardware key first so transient keygen failures cannot disable an
     * already-enrolled device, probes fresh generation only when needed,
     * caches definite hardware/software verdicts, and leaves transient probe
     * errors uncached so a later check can retry.
     */
    public static final class HardwareAvailabilityGate {
        public interface ExistingKeyCheck {
            boolean hasHardwareKey();
        }

        public interface FreshKeyProbe {
            /**
             * Returns {@code true} if hardware-backed, {@code false} if
             * software-only, or throws on a transient Keystore error.
             */
            boolean probe() throws Exception;
        }

        private volatile Boolean cached;

        public boolean check(ExistingKeyCheck existing, FreshKeyProbe fresh) {
            Boolean value = cached;
            if (value != null) {
                return value;
            }
            synchronized (this) {
                if (cached != null) {
                    return cached;
                }
                if (existing.hasHardwareKey()) {
                    cached = Boolean.TRUE;
                    return true;
                }
                try {
                    boolean supported = fresh.probe();
                    cached = supported;
                    return supported;
                } catch (Exception ignored) {
                    return false;
                }
            }
        }
    }

    /**
     * Single-prompt concurrency gate preventing stacked {@code BiometricPrompt}
     * invocations from overlapping on the Android activity.
     */
    public static final class PromptGate {
        private final AtomicBoolean active = new AtomicBoolean(false);

        public boolean tryAcquire() {
            return active.compareAndSet(false, true);
        }

        public void release() {
            active.set(false);
        }

        public boolean isActive() {
            return active.get();
        }
    }
}
