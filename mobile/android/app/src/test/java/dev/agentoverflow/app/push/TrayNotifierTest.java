package dev.agentoverflow.app.push;

import static org.junit.Assert.assertEquals;
import static org.junit.Assert.assertNull;
import static org.junit.Assert.assertTrue;

import com.getcapacitor.JSObject;
import com.getcapacitor.PluginCall;

import java.util.ArrayList;
import java.util.List;

import org.junit.Test;

/**
 * JVM unit tests for the revision/tombstone-gated {@link TrayNotifier} reducer
 * and 3-channel routing.
 */
public class TrayNotifierTest {

    private static final long NOW = 1_700_000_000_000L;
    private static final long FUTURE = NOW + 3_600_000L;

    private static final class RecordingTray implements TrayNotifier.Tray {
        final List<String> calls = new ArrayList<>();
        final List<TrayNotifier.Presentation> posted = new ArrayList<>();

        @Override
        public void post(TrayNotifier.Presentation presentation) {
            calls.add("post:" + presentation.tag + ":" + presentation.channelId);
            posted.add(presentation);
        }

        @Override
        public void cancel(String tag) {
            calls.add("cancel:" + tag);
        }
    }

    private static String envelope(String id, String backend, String kind, long rev, long exp, boolean retract, String title) {
        if (retract) {
            return String.format(
                    "{\"v\":1,\"id\":\"%s\",\"backend\":\"%s\",\"kind\":\"%s\",\"rev\":%d,\"exp\":%d,\"retract\":true}",
                    id, backend, kind, rev, exp);
        }
        return String.format(
                "{\"v\":1,\"id\":\"%s\",\"backend\":\"%s\",\"computer\":\"MacBook\",\"kind\":\"%s\",\"rev\":%d,\"exp\":%d,\"title\":\"%s\",\"body\":\"Completed\",\"target\":\"{\\\"kind\\\":\\\"thread\\\",\\\"threadId\\\":\\\"t-1\\\"}\"}",
                id, backend, kind, rev, exp, title);
    }

    @Test
    public void routesKindsOntoThreeAndroidChannelsWithRealTitleAndComputer() {
        RecordingTray tray = new RecordingTray();
        TrayNotifier notifier = new TrayNotifier(tray, new TrayStateStore(new TrayStateStore.MemoryKV()));

        notifier.apply(TrayNotifier.readEnvelope(envelope("approval:1", "be-1", "approval-needed", 1, FUTURE, false, "Approve deploy")), false, NOW);
        notifier.apply(TrayNotifier.readEnvelope(envelope("thread:1", "be-1", "turn-complete", 2, FUTURE, false, "Fix parser")), false, NOW);
        notifier.apply(TrayNotifier.readEnvelope(envelope("provider-auth:claude", "be-1", "provider-signed-out", 3, FUTURE, false, "Claude signed out")), false, NOW);

        assertEquals(List.of(
                "post:be-1|approval:1:ao-needs-you",
                "post:be-1|thread:1:ao-finished",
                "post:be-1|provider-auth:claude:ao-problems"), tray.calls);
        assertEquals("Fix parser", tray.posted.get(1).title);
        assertEquals("MacBook", tray.posted.get(1).computer);
    }

    @Test
    public void dropsStaleOutOfOrderRaiseAfterRetractionAndStaleRetractionAfterNewerRaise() {
        RecordingTray tray = new RecordingTray();
        TrayNotifier notifier = new TrayNotifier(tray, new TrayStateStore(new TrayStateStore.MemoryKV()));

        // Retraction rev=10 arrives BEFORE stale alert rev=9 -> rev=9 MUST NOT resurrect it.
        notifier.apply(TrayNotifier.readEnvelope(envelope("thread:1", "be-1", "turn-complete", 10, FUTURE, true, "")), false, NOW);
        notifier.apply(TrayNotifier.readEnvelope(envelope("thread:1", "be-1", "turn-complete", 9, FUTURE, false, "Old turn")), false, NOW);
        assertEquals(List.of("cancel:be-1|thread:1"), tray.calls);

        // Newer alert rev=12 arrives -> posts cleanly.
        notifier.apply(TrayNotifier.readEnvelope(envelope("thread:1", "be-1", "turn-complete", 12, FUTURE, false, "New turn")), false, NOW);
        // Out-of-order older retraction rev=11 arrives -> MUST NOT cancel rev=12.
        notifier.apply(TrayNotifier.readEnvelope(envelope("thread:1", "be-1", "turn-complete", 11, FUTURE, true, "")), false, NOW);
        assertEquals(List.of("cancel:be-1|thread:1", "post:be-1|thread:1:ao-finished"), tray.calls);
    }

    @Test
    public void dropsExpiredPresentations() {
        RecordingTray tray = new RecordingTray();
        TrayNotifier notifier = new TrayNotifier(tray, new TrayStateStore(new TrayStateStore.MemoryKV()));

        notifier.apply(TrayNotifier.readEnvelope(envelope("thread:1", "be-1", "turn-complete", 1, NOW - 1, false, "Stale")), false, NOW);
        assertTrue(tray.calls.isEmpty());
    }

    @Test
    public void dropsForegroundPresentationWhileAdvancingRevisionAndAlwaysAppliesRetraction() {
        RecordingTray tray = new RecordingTray();
        TrayNotifier notifier = new TrayNotifier(tray, new TrayStateStore(new TrayStateStore.MemoryKV()));

        // Foreground drops presentation for rev=5, but records rev=5 so a late rev=4 cannot appear.
        notifier.apply(TrayNotifier.readEnvelope(envelope("thread:1", "be-1", "turn-complete", 5, FUTURE, false, "Live")), true, NOW);
        notifier.apply(TrayNotifier.readEnvelope(envelope("thread:1", "be-1", "turn-complete", 4, FUTURE, false, "Older")), false, NOW);
        assertTrue(tray.calls.isEmpty());

        // Retraction ALWAYS cancels even in foreground.
        notifier.apply(TrayNotifier.readEnvelope(envelope("thread:1", "be-1", "turn-complete", 6, FUTURE, true, "")), true, NOW);
        assertEquals(List.of("cancel:be-1|thread:1"), tray.calls);
    }

    @Test
    public void preservesSilentFlagAndRejectsCrossBackendGrantSpoofing() {
        String silentJson = "{\"v\":1,\"id\":\"app-update\",\"backend\":\"be-1\",\"computer\":\"MacBook\",\"kind\":\"app-update\",\"rev\":1,\"exp\":"
                + FUTURE + ",\"silent\":true,\"title\":\"App update\",\"body\":\"Updated\",\"target\":\"{\\\"kind\\\":\\\"none\\\"}\"}";
        TrayNotifier.Action silent = TrayNotifier.readEnvelope(silentJson, "be-1");
        assertTrue(silent != null && silent.presentation != null && silent.presentation.silent);

        // Grant owned by be-1 must NOT accept an envelope claiming backend be-2.
        String wrongBackend = envelope("thread:1", "be-2", "turn-complete", 2, FUTURE, false, "Spoof");
        assertNull(TrayNotifier.readEnvelope(wrongBackend, "be-1"));

        // Grant owned by be-1 must NOT accept a target.backendId redirecting to be-2.
        String wrongTarget = "{\"v\":1,\"id\":\"thread:1\",\"backend\":\"be-1\",\"computer\":\"MacBook\",\"kind\":\"turn-complete\",\"rev\":3,\"exp\":"
                + FUTURE + ",\"title\":\"Spoof\",\"body\":\"Completed\",\"target\":\"{\\\"kind\\\":\\\"thread\\\",\\\"threadId\\\":\\\"t-1\\\",\\\"backendId\\\":\\\"be-2\\\"}\"}";
        assertNull(TrayNotifier.readEnvelope(wrongTarget, "be-1"));
    }

    @Test
    public void ignoresMalformedOrVersionlessEnvelope() {
        assertNull(TrayNotifier.readEnvelope(""));
        assertNull(TrayNotifier.readEnvelope("{\"v\":2,\"id\":\"x\"}"));
        assertNull(TrayNotifier.readEnvelope("{\"v\":1}"));
    }

    @Test
    public void replayedSocketRetractionCannotCancelNewerFcmRaise() {
        RecordingTray tray = new RecordingTray();
        TrayNotifier notifier = new TrayNotifier(tray, new TrayStateStore(new TrayStateStore.MemoryKV()));

        // FCM delivers raise at rev=6 first.
        notifier.apply(TrayNotifier.readEnvelope(envelope("thread:1", "be-1", "turn-complete", 6, FUTURE, false, "Newer")), false, NOW);
        // Replayed socket clear from earlier rev=5 arrives later: MUST be dropped.
        notifier.apply(TrayNotifier.Action.retraction("be-1|thread:1", 5, 0L), false, NOW);
        assertEquals(List.of("post:be-1|thread:1:ao-finished"), tray.calls);

        // Newer socket clear at rev=7 DOES cancel it.
        notifier.apply(TrayNotifier.Action.retraction("be-1|thread:1", 7, 0L), false, NOW);
        assertEquals(List.of("post:be-1|thread:1:ao-finished", "cancel:be-1|thread:1"), tray.calls);
    }

    @Test
    public void detachAuthorizationCheckFencesLatePost() {
        RecordingTray tray = new RecordingTray();
        TrayNotifier notifier = new TrayNotifier(tray, new TrayStateStore(new TrayStateStore.MemoryKV()));

        // Simulate grant already wiped by revokeGrant before applyLocked acquires the tray monitor.
        notifier.apply(
                TrayNotifier.readEnvelope(envelope("thread:1", "be-1", "turn-complete", 2, FUTURE, false, "Late")),
                false,
                NOW,
                () -> false);
        assertTrue(tray.calls.isEmpty());
    }

    @Test
    public void capacitorPluginCallReadsSmallIntegerRevisionAndRejectsStaleSocketClear() throws Exception {
        // Real Android JSON parses small integers like 11 as Integer (not Long),
        // where Capacitor's PluginCall.getLong returns null. PushPlugin.readRev
        // must decode 11L so a stale socket clear cannot cancel a newer FCM raise at 12.
        JSObject data = new JSObject("{\"id\":\"be-1|thread:1\",\"rev\":11}");
        PluginCall call = new PluginCall(null, "Push", "cb-1", "retract", data);
        long rev = PushPlugin.readRev(call);
        assertEquals(11L, rev);

        RecordingTray tray = new RecordingTray();
        TrayNotifier notifier = new TrayNotifier(tray, new TrayStateStore(new TrayStateStore.MemoryKV()));
        notifier.apply(TrayNotifier.readEnvelope(envelope("thread:1", "be-1", "turn-complete", 12, FUTURE, false, "New")), false, NOW);
        notifier.apply(TrayNotifier.Action.retraction(call.getString("id", ""), rev, 0L), false, NOW);
        assertEquals(List.of("post:be-1|thread:1:ao-finished"), tray.calls);
    }
}
