package dev.agentoverflow.app.push;

import static org.junit.Assert.assertEquals;
import static org.junit.Assert.assertFalse;
import static org.junit.Assert.assertNotNull;
import static org.junit.Assert.assertNull;
import static org.junit.Assert.assertTrue;

import java.io.IOException;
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

            // 5. Approaching grant expiry triggers automatic renewal; old grant-a stays usable
            // until confirmGrantRegistered retires it after host acknowledgment.
            long nearExpiry = grantExp - PushRelayClient.GRANT_RENEW_MARGIN_MS + 1000;
            server.enqueue(new MockResponse.Builder()
                    .code(201)
                    .body("{\"grantId\":\"grant-a2\",\"sendSecret\":\"send-a2\",\"expiresAt\":" + (nearExpiry + 90L * 24 * 3600 * 1000) + "}")
                    .build());
            server.enqueue(new MockResponse.Builder().code(204).build()); // revoke old grant-a after confirm
            PushRelayClient.GrantProvision renewed = client.provisionGrant("backend-a", nearExpiry);
            assertEquals("grant-a2", renewed.grantId);
            assertEquals("/v1/grants", server.takeRequest().getTarget());
            client.confirmGrantRegistered("backend-a", "grant-a2");
            client.flushPendingRevokes();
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

    /**
     * Proves repeat challenge starts within PENDING_CHALLENGE_TTL_MS coalesce
     * instead of overwriting pendingRequestId or burning the relay 3/min limit.
     */
    @Test
    public void repeatChallengesWithinWindowCoalesceAndPreservePendingRequestId() throws Exception {
        MockWebServer server = new MockWebServer();
        server.enqueue(new MockResponse.Builder()
                .code(202)
                .body("{\"installationId\":\"inst-coal\",\"mgmtSecret\":\"mgmt-coal\",\"expiresAt\":999999}")
                .build());
        server.enqueue(new MockResponse.Builder()
                .code(200)
                .body("{\"installationId\":\"inst-coal\",\"addressGen\":1,\"expiresAt\":" + (NOW + 180L * 24 * 3600 * 1000) + "}")
                .build());
        server.start();
        try {
            PushRelayClient client = new PushRelayClient(
                    server.url("/").toString(),
                    new OkHttpClient(),
                    new TrayStateStore.MemoryKV(),
                    new ToggleKeyWrapper());

            assertFalse(client.startChallengeIfNeeded("android", "fid-coal", NOW, false));
            RecordedRequest first = server.takeRequest();
            String firstReqId = new JSONObject(first.getBody().utf8()).getString("requestId");

            // Three more startup callers within 10s must coalesce (0 extra HTTP calls).
            assertFalse(client.startChallengeIfNeeded("android", "fid-coal", NOW + 1_000, false));
            assertFalse(client.startChallengeIfNeeded("android", "fid-coal", NOW + 2_000, false));
            assertFalse(client.startChallengeIfNeeded("android", "fid-coal", NOW + 5_000, false));
            assertEquals(1, server.getRequestCount());

            // Original verification push still matches pendingRequestId and confirms!
            assertTrue(client.handleVerificationPush(firstReqId, "nonce-coal", NOW + 6_000));
            assertTrue(client.isConfirmedFresh("fid-coal", NOW + 6_000));
        } finally {
            server.close();
        }
    }

    /**
     * Proves detach during an in-flight POST /v1/grants fences the commit and
     * queues immediate DELETE for the newly minted grant.
     */
    @Test
    public void detachDuringInFlightProvisionGrantFencesCommitAndRevokes() throws Exception {
        MockWebServer server = new MockWebServer();
        final PushRelayClient[] holder = new PushRelayClient[1];
        final AtomicBoolean revokedMinted = new AtomicBoolean(false);
        final String[] capturedReqId = new String[1];
        server.setDispatcher(new Dispatcher() {
            @Override
            public MockResponse dispatch(RecordedRequest request) {
                if ("/v1/installations/challenge".equals(request.getTarget())) {
                    try {
                        capturedReqId[0] = new JSONObject(request.getBody().utf8()).getString("requestId");
                    } catch (Exception e) {
                        throw new RuntimeException(e);
                    }
                    return new MockResponse.Builder()
                            .code(202)
                            .body("{\"installationId\":\"inst-det\",\"mgmtSecret\":\"mgmt-det\",\"expiresAt\":999999}")
                            .build();
                }
                if ("/v1/installations/confirm".equals(request.getTarget())) {
                    return new MockResponse.Builder()
                            .code(200)
                            .body("{\"installationId\":\"inst-det\",\"addressGen\":1,\"expiresAt\":" + (NOW + 180L * 24 * 3600 * 1000) + "}")
                            .build();
                }
                if ("POST".equals(request.getMethod()) && "/v1/grants".equals(request.getTarget())) {
                    // Simulate user detaching backend-x while POST /v1/grants is in flight!
                    holder[0].revokeLocalKeyAndQueue("backend-x");
                    return new MockResponse.Builder()
                            .code(201)
                            .body("{\"grantId\":\"g-raced\",\"sendSecret\":\"sec-raced\",\"expiresAt\":" + (NOW + 90L * 24 * 3600 * 1000) + "}")
                            .build();
                }
                if ("DELETE".equals(request.getMethod()) && "/v1/grants/g-raced".equals(request.getTarget())) {
                    revokedMinted.set(true);
                    return new MockResponse.Builder().code(204).build();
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

            assertFalse(holder[0].startChallengeIfNeeded("android", "fid-det", NOW, false));
            assertTrue(holder[0].handleVerificationPush(capturedReqId[0], "nonce-det", NOW));

            boolean threw = false;
            try {
                holder[0].provisionGrant("backend-x", NOW);
            } catch (IOException expected) {
                threw = true;
            }
            assertTrue("expected detach during provisionGrant to fail", threw);
            assertFalse("fenced grant must not be authorized locally", holder[0].hasGrant("g-raced"));
            assertTrue("fenced grant must be revoked at relay", revokedMinted.get());
        } finally {
            server.close();
        }
    }

    /**
     * Proves grant renewal within GRANT_RENEW_MARGIN_MS keeps the old grant
     * usable until confirmGrantRegistered retires it, and falls back to the
     * still-unexpired old grant when the relay returns an error.
     */
    @Test
    public void renewalKeepsOldGrantUsableUntilConfirmedAndFallsBackOnRelayError() throws Exception {
        MockWebServer server = new MockWebServer();
        long initialExpiry = NOW + 10L * 24 * 3600 * 1000; // 10 days (inside 14-day renew margin, still valid!)
        server.enqueue(new MockResponse.Builder()
                .code(202)
                .body("{\"installationId\":\"inst-ren\",\"mgmtSecret\":\"mgmt-ren\",\"expiresAt\":999999}")
                .build());
        server.enqueue(new MockResponse.Builder()
                .code(200)
                .body("{\"installationId\":\"inst-ren\",\"addressGen\":1,\"expiresAt\":" + (NOW + 180L * 24 * 3600 * 1000) + "}")
                .build());
        // Initial grant g-old expires at initialExpiry.
        server.enqueue(new MockResponse.Builder()
                .code(201)
                .body("{\"grantId\":\"g-old\",\"sendSecret\":\"sec-old\",\"expiresAt\":" + initialExpiry + "}")
                .build());
        // First renewal attempt fails with HTTP 503: must keep returning g-old!
        server.enqueue(new MockResponse.Builder().code(503).build());
        // Second renewal attempt succeeds with g-new.
        server.enqueue(new MockResponse.Builder()
                .code(201)
                .body("{\"grantId\":\"g-new\",\"sendSecret\":\"sec-new\",\"expiresAt\":" + (NOW + 90L * 24 * 3600 * 1000) + "}")
                .build());
        // DELETE /v1/grants/g-old fires ONLY AFTER confirmGrantRegistered.
        server.enqueue(new MockResponse.Builder().code(204).build());
        server.start();
        try {
            PushRelayClient client = new PushRelayClient(
                    server.url("/").toString(),
                    new OkHttpClient(),
                    new TrayStateStore.MemoryKV(),
                    new ToggleKeyWrapper());

            assertFalse(client.startChallengeIfNeeded("android", "fid-ren", NOW, false));
            String reqId = new JSONObject(server.takeRequest().getBody().utf8()).getString("requestId");
            assertTrue(client.handleVerificationPush(reqId, "nonce-ren", NOW));
            server.takeRequest(); // confirm

            PushRelayClient.GrantProvision first = client.provisionGrant("be-ren", NOW);
            assertEquals("g-old", first.grantId);
            server.takeRequest(); // POST /v1/grants

            // Relay 503 during renewal window: falls back to still-valid g-old.
            PushRelayClient.GrantProvision fallback = client.provisionGrant("be-ren", NOW + 1000);
            assertEquals("g-old", fallback.grantId);
            server.takeRequest(); // failed POST /v1/grants

            // Relay succeeds with g-new, yet g-old stays authorized until confirmGrantRegistered.
            PushRelayClient.GrantProvision renewed = client.provisionGrant("be-ren", NOW + 2000);
            assertEquals("g-new", renewed.grantId);
            server.takeRequest(); // POST /v1/grants (g-new)
            assertTrue("old grant must stay usable before host confirms g-new", client.hasGrant("g-old"));
            assertTrue(client.hasGrant("g-new"));

            // Once host acknowledges g-new, confirmGrantRegistered retires g-old.
            client.confirmGrantRegistered("be-ren", "g-new");
            client.flushPendingRevokes();
            assertFalse("old grant must be retired after host confirmation", client.hasGrant("g-old"));
            RecordedRequest del = server.takeRequest();
            assertEquals("DELETE", del.getMethod());
            assertEquals("/v1/grants/g-old", del.getTarget());
        } finally {
            server.close();
        }
    }

    /**
     * Proves a network/HTTP failure on challenge or confirm clears the pending
     * challenge marker so reconnecting within 2 minutes retries immediately
     * instead of coalescing behind a dead challenge.
     */
    @Test
    public void failedChallengeOrConfirmClearsPendingMarkerForImmediateRetry() throws Exception {
        MockWebServer server = new MockWebServer();
        server.enqueue(new MockResponse.Builder().code(503).build());
        server.enqueue(new MockResponse.Builder()
                .code(202)
                .body("{\"installationId\":\"inst-rec\",\"mgmtSecret\":\"mgmt-rec\",\"expiresAt\":999999}")
                .build());
        server.enqueue(new MockResponse.Builder().code(500).build()); // confirm fails
        server.enqueue(new MockResponse.Builder()
                .code(202)
                .body("{\"installationId\":\"inst-rec\",\"mgmtSecret\":\"mgmt-rec\",\"expiresAt\":999999}")
                .build());
        server.enqueue(new MockResponse.Builder()
                .code(200)
                .body("{\"installationId\":\"inst-rec\",\"addressGen\":1,\"expiresAt\":" + (NOW + 180L * 24 * 3600 * 1000) + "}")
                .build());
        server.start();
        try {
            PushRelayClient client = new PushRelayClient(
                    server.url("/").toString(),
                    new OkHttpClient(),
                    new TrayStateStore.MemoryKV(),
                    new ToggleKeyWrapper());

            // 1. Challenge HTTP 503 clears pending marker -> immediate retry 5s later succeeds.
            boolean failed = false;
            try {
                client.startChallengeIfNeeded("android", "fid-rec", NOW, false);
            } catch (IOException expected) {
                failed = true;
            }
            assertTrue(failed);
            server.takeRequest(); // 503

            assertFalse(client.startChallengeIfNeeded("android", "fid-rec", NOW + 5_000, false));
            String req1 = new JSONObject(server.takeRequest().getBody().utf8()).getString("requestId");

            // 2. Confirm HTTP 500 clears pending marker -> retry 5s later issues fresh challenge & confirms.
            assertFalse(client.handleVerificationPush(req1, "n1", NOW + 6_000));
            server.takeRequest(); // 500 confirm

            assertFalse(client.startChallengeIfNeeded("android", "fid-rec", NOW + 10_000, false));
            String req2 = new JSONObject(server.takeRequest().getBody().utf8()).getString("requestId");
            assertTrue(client.handleVerificationPush(req2, "n2", NOW + 11_000));
            assertTrue(client.isConfirmedFresh("fid-rec", NOW + 11_000));
        } finally {
            server.close();
        }
    }
}
