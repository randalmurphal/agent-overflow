package dev.agentoverflow.app.biometric;

import org.json.JSONObject;
import org.junit.Test;

import java.math.BigInteger;
import java.nio.charset.StandardCharsets;
import java.security.KeyPair;
import java.security.KeyPairGenerator;
import java.security.MessageDigest;
import java.security.Signature;
import java.security.interfaces.ECPublicKey;
import java.security.spec.ECGenParameterSpec;

import static org.junit.Assert.assertArrayEquals;
import static org.junit.Assert.assertEquals;
import static org.junit.Assert.assertFalse;
import static org.junit.Assert.assertNotEquals;
import static org.junit.Assert.assertNotNull;
import static org.junit.Assert.assertNull;
import static org.junit.Assert.assertThrows;
import static org.junit.Assert.assertTrue;

public class BiometricKeyCodecTest {

    @Test
    public void derToRaw64RoundTripsRealEcdsaP256Signatures() throws Exception {
        KeyPairGenerator kpg = KeyPairGenerator.getInstance("EC");
        kpg.initialize(new ECGenParameterSpec("secp256r1"));
        KeyPair kp = kpg.generateKeyPair();

        // Run multiple iterations to hit both 31-byte, 32-byte, and 33-byte (0x00-padded) DER ints.
        for (int i = 0; i < 64; i++) {
            byte[] msg = ("step-up-challenge-" + i).getBytes(StandardCharsets.UTF_8);
            Signature signer = Signature.getInstance("SHA256withECDSA");
            signer.initSign(kp.getPrivate());
            signer.update(msg);
            byte[] der = signer.sign();

            byte[] raw64 = BiometricKeyCodec.derToRaw64(der);
            assertEquals(64, raw64.length);

            byte[] reconstructedDer = BiometricKeyCodec.raw64ToDer(raw64);
            Signature verifier = Signature.getInstance("SHA256withECDSA");
            verifier.initVerify(kp.getPublic());
            verifier.update(msg);
            assertTrue("reconstructed DER must verify", verifier.verify(reconstructedDer));
        }
    }

    @Test
    public void ecPublicKeyToJwkJsonEmitsCanonicalRfc7638Format() throws Exception {
        KeyPairGenerator kpg = KeyPairGenerator.getInstance("EC");
        kpg.initialize(new ECGenParameterSpec("secp256r1"));
        ECPublicKey pub = (ECPublicKey) kpg.generateKeyPair().getPublic();

        String jwkJson = BiometricKeyCodec.ecPublicKeyToJwkJson(pub);
        assertTrue(jwkJson.startsWith("{\"crv\":\"P-256\",\"kty\":\"EC\",\"x\":\""));
        JSONObject parsed = new JSONObject(jwkJson);
        assertEquals("EC", parsed.getString("kty"));
        assertEquals("P-256", parsed.getString("crv"));
        assertEquals(32, BiometricKeyCodec.decodeBase64Url(parsed.getString("x")).length);
        assertEquals(32, BiometricKeyCodec.decodeBase64Url(parsed.getString("y")).length);
    }

    @Test
    public void toFixedUnsigned32LeftPadsShortCoordinates() {
        byte[] out = BiometricKeyCodec.toFixedUnsigned32(BigInteger.valueOf(0x2a));
        assertEquals(32, out.length);
        for (int i = 0; i < 31; i++) {
            assertEquals(0, out[i]);
        }
        assertEquals(0x2a, out[31]);
    }

    @Test
    public void derToRaw64RejectsMalformedInputs() {
        assertThrows(IllegalArgumentException.class, () -> BiometricKeyCodec.derToRaw64(null));
        assertThrows(IllegalArgumentException.class, () -> BiometricKeyCodec.derToRaw64(new byte[]{0x30, 0x00}));
        // Trailing garbage after a valid DER signature.
        byte[] valid = BiometricKeyCodec.raw64ToDer(new byte[64]);
        byte[] withGarbage = new byte[valid.length + 1];
        System.arraycopy(valid, 0, withGarbage, 0, valid.length);
        assertThrows(IllegalArgumentException.class, () -> BiometricKeyCodec.derToRaw64(withGarbage));
        // Negative r integer (high bit set without leading 0x00).
        byte[] neg = new byte[]{0x30, 0x06, 0x02, 0x01, (byte) 0x80, 0x02, 0x01, 0x01};
        assertThrows(IllegalArgumentException.class, () -> BiometricKeyCodec.derToRaw64(neg));
        // BER long-form length for a short P-256 SEQUENCE must be rejected.
        byte[] berLongLen = new byte[]{0x30, (byte) 0x81, 0x06, 0x02, 0x01, 0x01, 0x02, 0x01, 0x01};
        assertThrows(IllegalArgumentException.class, () -> BiometricKeyCodec.derToRaw64(berLongLen));
        // Redundant leading 0x00 on a positive integer whose next byte has high bit clear.
        byte[] redundantZero = new byte[]{0x30, 0x07, 0x02, 0x02, 0x00, 0x01, 0x02, 0x01, 0x01};
        assertThrows(IllegalArgumentException.class, () -> BiometricKeyCodec.derToRaw64(redundantZero));
    }

    @Test
    public void jwkThumbprintMatchesSha256OfCanonicalJson() throws Exception {
        KeyPairGenerator kpg = KeyPairGenerator.getInstance("EC");
        kpg.initialize(new ECGenParameterSpec("secp256r1"));
        ECPublicKey pub = (ECPublicKey) kpg.generateKeyPair().getPublic();

        String canonical = BiometricKeyCodec.ecPublicKeyToJwkJson(pub);
        byte[] expected = MessageDigest.getInstance("SHA-256")
                .digest(canonical.getBytes(StandardCharsets.UTF_8));
        assertEquals(BiometricKeyCodec.encodeBase64Url(expected), BiometricKeyCodec.jwkThumbprint(pub));
    }

    @Test
    public void candidateKeystoreAliasValidatesAndIsolatesFromBaseAlias() {
        String base = BiometricKeyCodec.keystoreAlias("mac-1");
        String candidate = BiometricKeyCodec.candidateKeystoreAlias("mac-1", "0123456789abcdef0123456789abcdef");
        assertTrue(candidate.startsWith(base + "_c_"));
        assertNotEquals(base, candidate);
        assertEquals("0123456789abcdef0123456789abcdef", BiometricKeyCodec.extractCandidateId("mac-1", candidate));
        assertNull(BiometricKeyCodec.extractCandidateId("mac-2", candidate));
        assertNull(BiometricKeyCodec.extractCandidateId("mac-1", base));
        assertThrows(IllegalArgumentException.class, () -> BiometricKeyCodec.candidateKeystoreAlias("mac-1", "short"));
        assertThrows(IllegalArgumentException.class, () -> BiometricKeyCodec.candidateKeystoreAlias("mac-1", "0123456789ABCDEF0123456789abcdef"));
    }

    @Test
    public void keystoreAliasIsDeterministicSafeAndDistinctPerBackend() {
        String home = BiometricKeyCodec.keystoreAlias("");
        String remoteA = BiometricKeyCodec.keystoreAlias("backend-uuid-a");
        String remoteB = BiometricKeyCodec.keystoreAlias("backend-uuid-b");

        assertEquals(home, BiometricKeyCodec.keystoreAlias(null));
        assertTrue(home.startsWith("ao_stepup_"));
        assertEquals(42, home.length());
        assertNotEquals(home, remoteA);
        assertNotEquals(remoteA, remoteB);
    }

    @Test
    public void base64UrlRoundTripsWithoutPadding() {
        byte[] data = new byte[]{0, 1, 2, (byte) 0xfb, (byte) 0xff};
        String encoded = BiometricKeyCodec.encodeBase64Url(data);
        assertFalse(encoded.contains("="));
        assertFalse(encoded.contains("+"));
        assertFalse(encoded.contains("/"));
        assertArrayEquals(data, BiometricKeyCodec.decodeBase64Url(encoded));
    }

    @Test
    public void pendingEntryRoundTripsCeremonyIdAndAcceptsLegacyFormat() {
        String encoded = BiometricKeyCodec.encodePendingEntry(
                "0123456789abcdef0123456789abcdef",
                1_700_000_000_000L,
                "cer-uuid-123"
        );
        BiometricKeyCodec.PendingEntry parsed = BiometricKeyCodec.parsePendingEntry(encoded);
        assertNotNull(parsed);
        assertEquals("0123456789abcdef0123456789abcdef", parsed.candidateId);
        assertEquals(1_700_000_000_000L, parsed.createdAtMs);
        assertEquals("cer-uuid-123", parsed.ceremonyId);

        BiometricKeyCodec.PendingEntry legacy = BiometricKeyCodec.parsePendingEntry(
                "0123456789abcdef0123456789abcdef:42"
        );
        assertNotNull(legacy);
        assertEquals("0123456789abcdef0123456789abcdef", legacy.candidateId);
        assertEquals(42L, legacy.createdAtMs);
        assertEquals("", legacy.ceremonyId);

        assertThrows(IllegalArgumentException.class, () ->
                BiometricKeyCodec.encodePendingEntry("0123456789abcdef0123456789abcdef", 1L, "bad:id"));
    }

    @Test
    public void hardwareAvailabilityGateProtectsExistingKeysAndCachesDefiniteVerdicts() {
        // 1. Existing hardware key returns true without invoking fresh key generation,
        //    even when fresh generation would throw a transient Keystore error.
        BiometricKeyCodec.HardwareAvailabilityGate enrolledGate = new BiometricKeyCodec.HardwareAvailabilityGate();
        int[] freshCalls = {0};
        assertTrue(enrolledGate.check(() -> true, () -> {
            freshCalls[0]++;
            throw new RuntimeException("transient keystore failure");
        }));
        assertEquals(0, freshCalls[0]);
        assertTrue(enrolledGate.check(() -> false, () -> {
            freshCalls[0]++;
            return false;
        }));
        assertEquals(0, freshCalls[0]);

        // 2. Definite software-only verdict is cached so subsequent calls do not re-probe.
        BiometricKeyCodec.HardwareAvailabilityGate swGate = new BiometricKeyCodec.HardwareAvailabilityGate();
        int[] swProbes = {0};
        assertFalse(swGate.check(() -> false, () -> {
            swProbes[0]++;
            return false;
        }));
        assertFalse(swGate.check(() -> false, () -> {
            swProbes[0]++;
            return true;
        }));
        assertEquals(1, swProbes[0]);

        // 3. Transient probe exception returns false without caching, so recovery succeeds on retry.
        BiometricKeyCodec.HardwareAvailabilityGate transientGate = new BiometricKeyCodec.HardwareAvailabilityGate();
        int[] attempts = {0};
        assertFalse(transientGate.check(() -> false, () -> {
            attempts[0]++;
            throw new RuntimeException("keystore busy");
        }));
        assertTrue(transientGate.check(() -> false, () -> {
            attempts[0]++;
            return true;
        }));
        assertTrue(transientGate.check(() -> false, () -> {
            attempts[0]++;
            return false;
        }));
        assertEquals(2, attempts[0]);
    }

    @Test
    public void promptGateSerializesConcurrentAttempts() {
        BiometricKeyCodec.PromptGate gate = new BiometricKeyCodec.PromptGate();
        assertFalse(gate.isActive());
        assertTrue(gate.tryAcquire());
        assertTrue(gate.isActive());
        assertFalse(gate.tryAcquire());
        gate.release();
        assertFalse(gate.isActive());
        assertTrue(gate.tryAcquire());
    }
}
