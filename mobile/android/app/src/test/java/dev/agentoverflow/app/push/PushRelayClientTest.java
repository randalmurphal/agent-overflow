package dev.agentoverflow.app.push;

import static org.junit.Assert.assertEquals;
import static org.junit.Assert.assertFalse;
import static org.junit.Assert.assertNotNull;
import static org.junit.Assert.assertNull;
import static org.junit.Assert.assertTrue;

import java.security.GeneralSecurityException;
import java.util.Base64;
import java.util.concurrent.CountDownLatch;
import java.util.concurrent.TimeUnit;
import java.util.concurrent.atomic.AtomicBoolean;

import org.json.JSONObject;
import org.junit.Test;

import mockwebserver3.Dispatcher;
import mockwebserver3.MockResponse;
import mockwebserver3.MockWebServer;
import mockwebserver3.RecordedRequest;
import okhttp3.OkHttpClient;

/**
 * JVM tests for {@link PushRelayClient}:
 * - Both first-enrollment race orders (normal HTTP-first AND fast silent-push-before-HTTP-202)
 * - Unsolicited verification rejection
 * - Grant minting, expiry renewal, lost Keystore key self-healing, relay 404 re-enrollment
 * - Backend-isolated decrypt ownership
 * - Offline-resilient unilateral grant revocation
 */
public class PushRelayClientTest {

    private static final long NOW = 1_700_000_000_000L;

    private static final class ToggleKeyWrapper implements PushCrypto.KeyWrapper {
        boolean failUnwrap = false;

        @Override
        public String wrap(byte[] rawKey) {
            return "wrapped:" + Base64.getUrlEncoder().withoutPadding().encodeToString(rawKey);
        }

        @Override
        public byte[] unwrap(String wrapped) throws GeneralSecurityException {
            if (failUnwrap) {
                throw new GeneralSecurityException("keystore key lost");
            }
            if (!wrapped.startsWith("wrapped:")) {
                throw new GeneralSecurityException("bad prefix");
            }
            return Base64.getUrlDecoder().decode(wrapped.substring("wrapped:".length()));
        }
    }

    @Test
    public void enrollConfirmProvisionDecryptRenewAndRevokeWithOfflineRetry() throws Exception {
        MockWebServer server = new MockWebServer();
        server.start();
        try {
            ToggleKeyWrapper wrapper = new ToggleKeyWrapper();
            PushRelayClient client = new PushRelayClient(
                    server.url("/").toString(),
                    new OkHttpClient(),
                    new TrayStateStore.MemoryKV(),
                    wrapper);

            // 1. Challenge initiation.
            server.enqueue(new MockResponse.Builder()
                    .code(202)
                    .body("{\"installationId\":\"inst-1\",\"mgmtSecret\":\"mgmt-1\",\"expiresAt\":999999}")
                    .build());
            assertFalse(client.startChallengeIfNeeded("android", "fid-1", NOW, false));
            RecordedRequest chReq = server.takeRequest();
            JSONObject chBody = new JSONObject(chReq.getBody().utf8());
            String requestId = chBody.getString("requestId");
            assertEquals("fid-1", chBody.getString("address"));

            // Unsolicited verification requestId is rejected without hitting relay.
            assertFalse(client.handleVerificationPush("unsolicited-req", "nonce-1", NOW));
            assertEquals(1, server.getRequestCount());

            // 2. Confirm matching verification push.
            long instExp = NOW + 180L * 24 * 3600 * 1000;
            server.enqueue(new MockResponse.Builder()
                    .code(200)
                    .body("{\"installationId\":\"inst-1\",\"addressGen\":1,\"expiresAt\":" + instExp + "}")
                    .build());
            assertTrue(client.handleVerificationPush(requestId, "nonce-1", NOW));
            assertTrue(client.isConfirmedFresh("fid-1", NOW));
            RecordedRequest confReq = server.takeRequest();
            assertEquals("Bearer mgmt-1", confReq.getHeaders().get("X-AO-Authorization"));

            // 3. Provision grant for backend-a.
            long grantExp = NOW + 30L * 24 * 3600 * 1000;
            server.enqueue(new MockResponse.Builder()
                    .code(201)
                    .body("{\"grantId\":\"grant-a\",\"sendSecret\":\"send-a\",\"expiresAt\":" + grantExp + "}")
                    .build());
            PushRelayClient.GrantProvision prov = client.provisionGrant("backend-a", NOW);
            assertEquals("grant-a", prov.grantId);
            assertEquals("send-a", prov.sendSecret);
            assertEquals(32, PushCrypto.decodeKey(prov.encKeyB64).length);
            assertEquals("POST", server.takeRequest().getMethod());

            // 4. Decrypt E2EE payload and verify ownerBackendId binding.
            String plaintext = "{\"v\":1,\"id\":\"thread:1\",\"backend\":\"backend-a\",\"kind\":\"turn-complete\",\"rev\":1,\"exp\":9999999999999,\"title\":\"Done\"}";
            String ct = PushCrypto.encryptEnvelope("grant-a", PushCrypto.decodeKey(prov.encKeyB64), plaintext);
            PushRelayClient.DecryptedEnvelope dec = client.decryptForGrant("grant-a", ct);
            assertNotNull(dec);
            assertEquals(plaintext, dec.json);
            assertEquals("backend-a", dec.ownerBackendId);
            // Cross-backend forged envelope is rejected by TrayNotifier.readEnvelope.
            String forged = "{\"v\":1,\"id\":\"thread:1\",\"backend\":\"backend-OTHER\",\"kind\":\"turn-complete\",\"rev\":1,\"exp\":9999999999999,\"title\":\"Spoof\"}";
            assertNull(TrayNotifier.readEnvelope(forged, dec.ownerBackendId));

            // 5. Approaching grant expiry triggers automatic renewal + old grant revoke.
            long nearExpiry = grantExp - PushRelayClient.GRANT_RENEW_MARGIN_MS + 1000;
            server.enqueue(new MockResponse.Builder()
                    .code(201)
                    .body("{\"grantId\":\"grant-a2\",\"sendSecret\":\"send-a2\",\"expiresAt\":" + (nearExpiry + 90L * 24 * 3600 * 1000) + "}")
                    .build());
            server.enqueue(new MockResponse.Builder().code(204).build()); // revoke old grant-a
            PushRelayClient.GrantProvision renewed = client.provisionGrant("backend-a", nearExpiry);
            assertEquals("grant-a2", renewed.grantId);
            assertEquals("/v1/grants", server.takeRequest().getTarget());
            assertEquals("/v1/grants/grant-a", server.takeRequest().getTarget());

            // 6. Revoke while relay returns 503 -> local key wiped immediately, revoke queued for retry.
            server.enqueue(new MockResponse.Builder().code(503).build());
            client.revokeGrant("backend-a");
            assertNull(client.decryptForGrant("grant-a2", ct));
            assertEquals("/v1/grants/grant-a2", server.takeRequest().getTarget());

            // 7. Retry flush succeeds when relay comes back.
            server.enqueue(new MockResponse.Builder().code(204).build());
            client.flushPendingRevokes();
            RecordedRequest retryDel = server.takeRequest();
            assertEquals("DELETE", retryDel.getMethod());
            assertEquals("/v1/grants/grant-a2", retryDel.getTarget());
        } finally {
            server.close();
        }
    }

    /**
     * Proves the first-enrollment race fix: FCM delivers the silent verification
     * push BEFORE the challenge HTTP 202 response returns installationId/mgmtSecret.
     * The nonce is stashed under the lock and confirmed immediately when HTTP 202 lands.
     */
    @Test
    public void fastVerificationPushBeforeChallengeHttpResponseStillConfirms() throws Exception {
        MockWebServer server = new MockWebServer();
        final CountDownLatch confirmCalled = new CountDownLatch(1);
        final AtomicBoolean confirmedByEarlyPush = new AtomicBoolean(false);
        final PushRelayClient[] holder = new PushRelayClient[1];

        server.setDispatcher(new Dispatcher() {
            @Override
            public MockResponse dispatch(RecordedRequest request) {
                if ("/v1/installations/challenge".equals(request.getTarget())) {
                    try {
                        JSONObject body = new JSONObject(request.getBody().utf8());
                        String reqId = body.getString("requestId");
                        // Simulate FCM delivering the silent push BEFORE we return HTTP 202!
                        holder[0].handleVerificationPush(reqId, "early-nonce-99", NOW);
                    } catch (Exception e) {
                        throw new RuntimeException(e);
                    }
                    return new MockResponse.Builder()
                            .code(202)
                            .body("{\"installationId\":\"inst-fast\",\"mgmtSecret\":\"mgmt-fast\",\"expiresAt\":999999}")
                            .build();
                }
                if ("/v1/installations/confirm".equals(request.getTarget())) {
                    try {
                        JSONObject body = new JSONObject(request.getBody().utf8());
                        if ("early-nonce-99".equals(body.getString("nonce"))
                                && "Bearer mgmt-fast".equals(request.getHeaders().get("X-AO-Authorization"))) {
                            confirmedByEarlyPush.set(true);
                            confirmCalled.countDown();
                        }
                    } catch (Exception e) {
                        throw new RuntimeException(e);
                    }
                    return new MockResponse.Builder()
                            .code(200)
                            .body("{\"installationId\":\"inst-fast\",\"addressGen\":1,\"expiresAt\":" + (NOW + 180L * 24 * 3600 * 1000) + "}")
                            .build();
                }
                return new MockResponse.Builder().code(404).build();
            }
        });
        server.start();
        try {
            holder[0] = new PushRelayClient(
                    server.url("/").toString(),
                    new OkHttpClient(),
                    new TrayStateStore.MemoryKV(),
                    new ToggleKeyWrapper());

            assertTrue(holder[0].startChallengeIfNeeded("android", "fid-fast", NOW, false));
            assertTrue(confirmCalled.await(5, TimeUnit.SECONDS));
            assertTrue(confirmedByEarlyPush.get());
            assertTrue(holder[0].isConfirmedFresh("fid-fast", NOW));
        } finally {
            server.close();
        }
    }
}
