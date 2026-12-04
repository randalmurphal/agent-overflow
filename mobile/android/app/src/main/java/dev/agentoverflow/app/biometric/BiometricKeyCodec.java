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
 * alias derivation, and single-prompt gate free of Android runtime calls allows
 * full JVM unit test coverage under {@code testDebugUnitTest}.
 */
public final class BiometricKeyCodec {

    static final int P256_COORD_BYTES = 32;
    static final int RAW_SIG_BYTES = 2 * P256_COORD_BYTES;
    private static final String ALIAS_PREFIX = "ao_stepup_";

    private BiometricKeyCodec() {}

    /**
     * Derives a safe, collision-resistant Android Keystore alias from an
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
     * Converts an ASN.1 DER encoded ECDSA P-256 signature
     * ({@code SEQUENCE { INTEGER r, INTEGER s }}) into a 64-byte raw {@code r||s}
     * signature. Rejects malformed lengths, negative integers, or trailing bytes.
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
        if ((seqLen & 0x80) != 0) {
            int lenBytes = seqLen & 0x7f;
            if (lenBytes != 1 || pos >= der.length) {
                throw new IllegalArgumentException("unsupported DER SEQUENCE length encoding");
            }
            seqLen = der[pos++] & 0xff;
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
        if (len == 0 || pos + 2 + len > der.length) {
            throw new IllegalArgumentException("invalid DER INTEGER length");
        }
        int start = pos + 2;
        if ((der[start] & 0x80) != 0) {
            throw new IllegalArgumentException("DER INTEGER must be non-negative");
        }
        int trimmedStart = start;
        int trimmedLen = len;
        while (trimmedLen > 1 && der[trimmedStart] == 0) {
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
