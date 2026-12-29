package dev.agentoverflow.app.push;

import static org.junit.Assert.assertEquals;
import static org.junit.Assert.assertFalse;
import static org.junit.Assert.assertNotNull;
import static org.junit.Assert.assertNull;
import static org.junit.Assert.assertTrue;

import java.security.GeneralSecurityException;
import java.util.Base64;

import org.json.JSONObject;
import org.junit.Test;

import mockwebserver3.MockResponse;
import mockwebserver3.MockWebServer;
import mockwebserver3.RecordedRequest;
import okhttp3.OkHttpClient;

/**
 * JVM tests for {@link PushRelayClient}: challenge/confirm, unsolicited
 * challenge refusal, grant minting, Keystore-seam E2EE decryption, and
 * offline-resilient unilateral grant revocation.
 */
public class PushRelayClientTest {

    private static final class IdentityKeyWrapper implements PushCrypto.KeyWrapper {
        @Override
        public String wrap(byte[] rawKey) {
            return "wrapped:" + Base64.getUrlEncoder().withoutPadding().encodeToString(rawKey);
        }

        @Override
        public byte[] unwrap(String wrapped) throws GeneralSecurityException {
            if (!wrapped.startsWith("wrapped:")) {
                throw new GeneralSecurityException("bad prefix");
            }
            return Base64.getUrlDecoder().decode(wrapped.substring("wrapped:".length()));
        }
    }

    @Test
    public void enrollConfirmProvisionDecryptAndRevokeWithOfflineRetry() throws Exception {
        MockWebServer server = new MockWebServer();
        server.start();
        try {
            PushRelayClient client = new PushRelayClient(
                    server.url("/").toString(),
                    new OkHttpClient(),
                    new TrayStateStore.MemoryKV(),
                    new IdentityKeyWrapper());

            // 1. Challenge initiation.
            server.enqueue(new MockResponse.Builder()
                    .code(202)
                    .body("{\"installationId\":\"inst-1\",\"mgmtSecret\":\"mgmt-1\",\"expiresAt\":999999}")
                    .build());
            assertFalse(client.startChallengeIfNeeded("android", "fid-1"));
            RecordedRequest chReq = server.takeRequest();
            JSONObject chBody = new JSONObject(chReq.getBody().utf8());
            String requestId = chBody.getString("requestId");
            assertEquals("fid-1", chBody.getString("address"));

            // Unsolicited verification requestId is rejected without hitting relay.
            assertFalse(client.handleVerificationPush("unsolicited-req", "nonce-1"));
            assertEquals(1, server.getRequestCount());

            // 2. Confirm matching verification push.
            server.enqueue(new MockResponse.Builder()
                    .code(200)
                    .body("{\"installationId\":\"inst-1\",\"addressGen\":1}")
                    .build());
            assertTrue(client.handleVerificationPush(requestId, "nonce-1"));
            assertTrue(client.isConfirmedFor("fid-1"));
            RecordedRequest confReq = server.takeRequest();
            assertEquals("Bearer mgmt-1", confReq.getHeaders().get("Authorization"));

            // 3. Provision grant for backend-A.
            server.enqueue(new MockResponse.Builder()
                    .code(201)
                    .body("{\"grantId\":\"grant-a\",\"sendSecret\":\"send-a\",\"expiresAt\":999999}")
                    .build());
            PushRelayClient.GrantProvision prov = client.provisionGrant("backend-a");
            assertEquals("grant-a", prov.grantId);
            assertEquals("send-a", prov.sendSecret);
            assertEquals(32, PushCrypto.decodeKey(prov.encKeyB64).length);
            RecordedRequest grantReq = server.takeRequest();
            assertEquals("POST", grantReq.getMethod());
            assertEquals("/v1/grants", grantReq.getTarget());

            // 4. Decrypt E2EE payload encrypted with provisioned key.
            String plaintext = "{\"v\":1,\"id\":\"thread:1\",\"backend\":\"backend-a\",\"kind\":\"turn-complete\",\"rev\":1,\"exp\":9999999999999,\"title\":\"Done\"}";
            String ct = PushCrypto.encryptEnvelope("grant-a", PushCrypto.decodeKey(prov.encKeyB64), plaintext);
            assertEquals(plaintext, client.decryptForGrant("grant-a", ct));

            // 5. Revoke while relay returns 503 -> local key wiped immediately, revoke queued for retry.
            server.enqueue(new MockResponse.Builder().code(503).build());
            client.revokeGrant("backend-a");
            assertNull("local decryption must fail immediately after revoke", client.decryptForGrant("grant-a", ct));
            RecordedRequest failedDel = server.takeRequest();
            assertEquals("DELETE", failedDel.getMethod());
            assertEquals("/v1/grants/grant-a", failedDel.getTarget());

            // 6. Retry flush succeeds when relay comes back.
            server.enqueue(new MockResponse.Builder().code(204).build());
            client.flushPendingRevokes();
            RecordedRequest retryDel = server.takeRequest();
            assertEquals("DELETE", retryDel.getMethod());
            assertEquals("/v1/grants/grant-a", retryDel.getTarget());
            assertNotNull(retryDel.getHeaders().get("Authorization"));
        } finally {
            server.close();
        }
    }
}
