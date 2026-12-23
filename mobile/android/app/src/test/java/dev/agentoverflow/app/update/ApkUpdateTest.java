package dev.agentoverflow.app.update;

import static org.junit.Assert.assertArrayEquals;
import static org.junit.Assert.assertEquals;
import static org.junit.Assert.assertFalse;
import static org.junit.Assert.assertNull;
import static org.junit.Assert.assertSame;
import static org.junit.Assert.assertThrows;
import static org.junit.Assert.assertTrue;

import static org.mockito.Mockito.mock;
import static org.mockito.Mockito.when;

import android.content.Context;
import android.content.pm.PackageInfo;
import android.content.pm.PackageInstaller;
import android.content.pm.PackageManager;

import java.io.ByteArrayOutputStream;
import java.io.File;
import java.io.IOException;
import java.io.OutputStream;
import java.net.InetAddress;
import java.net.UnknownHostException;
import java.nio.charset.StandardCharsets;
import java.nio.file.Files;
import java.util.ArrayList;
import java.util.Arrays;
import java.util.Collections;
import java.util.List;
import java.util.function.Predicate;

import mockwebserver3.MockResponse;
import mockwebserver3.MockWebServer;
import okhttp3.Dns;
import okhttp3.HttpUrl;
import okhttp3.OkHttpClient;
import okio.Buffer;
import org.junit.Rule;
import org.junit.Test;
import org.junit.rules.TemporaryFolder;

public class ApkUpdateTest {

    @Rule
    public final TemporaryFolder temp = new TemporaryFolder();

    private static final Predicate<HttpUrl> LOCALHOST = url -> url.host().equals("localhost");

    /** Records what {@link ApkDownload} did with its sink. */
    private static final class Capture implements ApkDownload.Sink, ApkDownload.Progress {
        final ByteArrayOutputStream bytes = new ByteArrayOutputStream();
        final List<long[]> progress = new ArrayList<>();
        long total = Long.MIN_VALUE;
        int opened;
        boolean closed;

        @Override
        public OutputStream open(long total) {
            this.total = total;
            opened++;
            return new OutputStream() {
                @Override
                public void write(int b) {
                    bytes.write(b);
                }

                @Override
                public void write(byte[] b, int off, int len) {
                    bytes.write(b, off, len);
                }

                @Override
                public void close() {
                    closed = true;
                }
            };
        }

        @Override
        public void update(long written, long total) {
            progress.add(new long[] {written, total});
        }
    }

    /** Resolves only localhost, and records every name it was asked for. */
    private static final class RecordingDns implements Dns {
        final List<String> asked = Collections.synchronizedList(new ArrayList<>());

        @Override
        public List<InetAddress> lookup(String hostname) throws UnknownHostException {
            asked.add(hostname);
            if (!hostname.equals("localhost")) {
                throw new UnknownHostException("the test resolves only localhost, not " + hostname);
            }
            return Dns.SYSTEM.lookup(hostname);
        }
    }

    private static byte[] payload(int size) {
        byte[] data = new byte[size];
        for (int i = 0; i < size; i++) {
            data[i] = (byte) (i * 31);
        }
        return data;
    }

    private static MockWebServer server() throws IOException {
        MockWebServer server = new MockWebServer();
        server.start();
        return server;
    }

    private static HttpUrl local(MockWebServer server, String path) {
        return server.url(path).newBuilder().host("localhost").build();
    }

    private static ApkDownload download(long maxBytes) {
        return new ApkDownload(ApkDownload.client(new OkHttpClient()), maxBytes, LOCALHOST);
    }

    // ---- ApkRelease --------------------------------------------------

    @Test
    public void mainUsesOnlyUploadedApksAndBuildsItsOwnUrl() throws Exception {
        String json = """
                {"prerelease":true,"draft":false,"tag_name":"android-main","assets":[
                  {"name":"agent-overflow-android-55.apk","state":"uploaded","url":"http://evil.example/"},
                  {"name":"agent-overflow-android-99.apk","state":"starter"},
                  {"name":"agent-overflow-android-999.apk.extra","state":"uploaded"},
                  {"name":"agent-overflow-android-42.apk","state":"uploaded"}]}
                """;
        assertEquals(55, ApkRelease.latestMain(metadata(json)));
        assertEquals("https://github.com/randalmurphal/agent-overflow/releases/download/android-main/agent-overflow-android-55.apk",
                ApkRelease.downloadUrl("main.55", 55).toString());
        assertThrows(IllegalArgumentException.class, () -> ApkRelease.downloadUrl("main.55", 54));
        assertFalse(ApkRelease.allowedHop("https", "api.github.com"));
        assertThrows(IOException.class, () -> ApkRelease.latestMain(metadata(" ".repeat(131073))));
    }

    private static OkHttpClient metadata(String body) {
        return ApkDownload.client(new OkHttpClient()).newBuilder().addInterceptor(chain -> {
            assertEquals("https://api.github.com/repos/randalmurphal/agent-overflow/releases/tags/android-main",
                    chain.request().url().toString());
            return new okhttp3.Response.Builder().request(chain.request()).protocol(okhttp3.Protocol.HTTP_1_1)
                    .code(200).message("OK").body(okhttp3.ResponseBody.create(body, null)).build();
        }).build();
    }

    @Test
    @SuppressWarnings("deprecation")
    public void cachedArchiveMustMatchThisAppAndTheExactNewerBuild() throws Exception {
        Context context = mock(Context.class);
        PackageManager manager = mock(PackageManager.class);
        PackageInfo info = mock(PackageInfo.class);
        File apk = temp.newFile("update.apk");
        when(context.getPackageManager()).thenReturn(manager);
        when(context.getPackageName()).thenReturn("dev.agentoverflow.app");
        when(manager.getPackageArchiveInfo(apk.getPath(), 0)).thenReturn(info);
        info.packageName = "other.package";
        info.versionName = "main.348";
        info.versionCode = 348;
        when(info.getLongVersionCode()).thenReturn(348L);
        assertFalse(ApkUpdatePlugin.matches(context, apk, "main.348", 348, 18));
        info.packageName = "dev.agentoverflow.app";
        assertTrue(ApkUpdatePlugin.matches(context, apk, "main.348", 348, 18));
        assertFalse(ApkUpdatePlugin.matches(context, apk, "main.348", 349, 18));
        assertFalse(ApkUpdatePlugin.matches(context, apk, "main.349", 348, 18));
        assertFalse(ApkUpdatePlugin.matches(context, apk, "main.348", 348, 348));
    }

    @Test
    public void preparationRechecksTheCacheAndNeverKeepsAnInvalidOrCancelledDownload() throws Exception {
        ApkCache cache = new ApkCache(temp.getRoot());
        try (MockWebServer server = server()) {
            HttpUrl url = local(server, "/apk");
            for (String text : List.of("apk", "wrong", "apk", "apk")) {
                server.enqueue(new MockResponse.Builder().body(text).build());
            }
            File ready = cache.prepare(download(100), url, "main.55", file -> file.length() == 3, new Capture());
            assertEquals(ready, cache.prepare(download(100), url, "main.55", file -> true, new Capture()));
            assertEquals(1, server.getRequestCount());
            assertThrows(IOException.class, () ->
                    cache.prepare(download(100), url, "main.56", file -> false, new Capture()));
            assertFalse(ready.exists());
            assertEquals(0, temp.getRoot().list().length);
            ApkDownload cancelled = download(100);
            assertThrows(ApkDownload.Cancelled.class, () ->
                    cache.prepare(cancelled, url, "main.56", file -> true, (written, total) -> cancelled.cancel()));
            assertEquals(0, temp.getRoot().list().length);
            assertTrue(cache.prepare(download(100), url, "main.56", file -> true, new Capture()).isFile());
            cache.clear();
            assertFalse(ready.exists());
        }
    }

    @Test
    public void buildsTheReleaseUrlFromAPublishedVersionOnly() {
        assertEquals("https://github.com/randalmurphal/agent-overflow/releases/download/v1.12.0/agent-overflow-android.apk",
                ApkRelease.downloadUrl("1.12.0").toString());
        for (String refused : Arrays.asList(null, "", "1.2", "01.2.3", "1.2.3-dev.20261208", "1.2.3+build",
                "1.2.3/../../evil", "v1.2.3", "1.2.3 ", "1.2.3\n", "1234567890.0.0")) {
            assertFalse(String.valueOf(refused), ApkRelease.isRelease(refused));
            assertThrows(IllegalArgumentException.class, () -> ApkRelease.downloadUrl(refused));
        }
    }

    @Test
    public void allowsOnlyHttpsHopsToGitHubReleaseHosts() {
        assertTrue(ApkRelease.allowedHop("https", "github.com"));
        assertTrue(ApkRelease.allowedHop("https", "objects.githubusercontent.com"));
        assertTrue(ApkRelease.allowedHop("https", "release-assets.githubusercontent.com"));
        assertTrue(ApkRelease.allowedHop("https", "GitHub.com"));
        assertFalse(ApkRelease.allowedHop("http", "github.com"));
        assertFalse(ApkRelease.allowedHop("http", "objects.githubusercontent.com"));
        assertFalse(ApkRelease.allowedHop("https", "github.com.evil.example"));
        assertFalse(ApkRelease.allowedHop("https", "evilgithubusercontent.com"));
        assertFalse(ApkRelease.allowedHop("https", "githubusercontent.com.evil.example"));
        assertFalse(ApkRelease.allowedHop("https", null));
        assertTrue(ApkRelease.isAllowedUrl(ApkRelease.downloadUrl("1.2.3")));
        assertFalse(ApkRelease.isAllowedUrl(HttpUrl.get("http://github.com/x")));
        assertFalse(ApkRelease.isAllowedUrl(null));
    }

    // ---- ApkDownload -------------------------------------------------

    @Test
    public void streamsTheApkIntoTheSinkAndEndsProgressAtTheTotal() throws Exception {
        byte[] apk = payload(700 * 1024);
        try (MockWebServer server = server()) {
            server.enqueue(new MockResponse.Builder().body(new Buffer().write(apk)).build());
            Capture capture = new Capture();
            long written = download(ApkRelease.MAX_BYTES).fetch(local(server, "/apk"), "1.2.3", capture, capture);
            assertEquals(apk.length, written);
            assertArrayEquals(apk, capture.bytes.toByteArray());
            assertEquals(apk.length, capture.total);
            assertEquals(1, capture.opened);
            assertTrue(capture.closed);
            long[] last = capture.progress.get(capture.progress.size() - 1);
            assertEquals(apk.length, last[0]);
            assertEquals(apk.length, last[1]);
            // Bounded bridge traffic: one event per >= 256 KiB, plus the end.
            assertTrue(capture.progress.size() <= 4);
        }
    }

    @Test
    public void aMissingReleaseAssetSaysNoApkWasPublishedAndOpensNoSink() throws Exception {
        try (MockWebServer server = server()) {
            server.enqueue(new MockResponse.Builder().code(404).body("Not Found").build());
            Capture capture = new Capture();
            IOException failure = assertThrows(IOException.class,
                    () -> download(ApkRelease.MAX_BYTES).fetch(local(server, "/apk"), "1.2.3", capture, capture));
            assertEquals("No Android APK was published for version 1.2.3.", failure.getMessage());
            assertEquals(0, capture.opened);
        }
    }

    @Test
    public void anotherHttpFailureNamesTheStatus() throws Exception {
        try (MockWebServer server = server()) {
            server.enqueue(new MockResponse.Builder().code(503).build());
            Capture capture = new Capture();
            IOException failure = assertThrows(IOException.class,
                    () -> download(ApkRelease.MAX_BYTES).fetch(local(server, "/apk"), "1.2.3", capture, capture));
            assertEquals("GitHub answered HTTP 503 for the Android APK of version 1.2.3.", failure.getMessage());
            assertEquals(0, capture.opened);
        }
    }

    @Test
    public void aNetworkFailureIsWordedAsADownloadFailure() throws Exception {
        HttpUrl gone;
        try (MockWebServer server = server()) {
            gone = local(server, "/apk");
        }
        Capture capture = new Capture();
        IOException failure = assertThrows(IOException.class,
                () -> download(ApkRelease.MAX_BYTES).fetch(gone, "1.2.3", capture, capture));
        assertTrue(failure.getMessage(), failure.getMessage().startsWith("The update could not be downloaded: "));
        assertEquals(0, capture.opened);
    }

    @Test
    public void aSinkThatCannotOpenIsWordedAsAnInstallerFailure() throws Exception {
        try (MockWebServer server = server()) {
            server.enqueue(new MockResponse.Builder().body("apk").build());
            IOException failure = assertThrows(IOException.class, () -> download(ApkRelease.MAX_BYTES)
                    .fetch(local(server, "/apk"), "1.2.3", total -> { throw new IOException("no space"); }, (w, t) -> {}));
            assertEquals("Android could not start the update: no space", failure.getMessage());
        }
    }

    @Test
    public void aDeclaredSizeOverTheBoundIsRefusedBeforeAnythingIsWritten() throws Exception {
        try (MockWebServer server = server()) {
            server.enqueue(new MockResponse.Builder().body(new Buffer().write(payload(2048))).build());
            Capture capture = new Capture();
            IOException failure = assertThrows(IOException.class,
                    () -> download(1024).fetch(local(server, "/apk"), "1.2.3", capture, capture));
            assertTrue(failure.getMessage(), failure.getMessage().contains("larger than"));
            assertEquals(0, capture.opened);
        }
    }

    @Test
    public void anUndeclaredSizeOverTheBoundStopsMidStream() throws Exception {
        try (MockWebServer server = server()) {
            server.enqueue(new MockResponse.Builder().chunkedBody(new Buffer().write(payload(300 * 1024)), 4096).build());
            Capture capture = new Capture();
            IOException failure = assertThrows(IOException.class,
                    () -> download(100 * 1024).fetch(local(server, "/apk"), "1.2.3", capture, capture));
            assertTrue(failure.getMessage(), failure.getMessage().contains("larger than"));
            assertEquals(-1, capture.total);
            assertTrue(capture.bytes.size() <= 100 * 1024);
            assertTrue(capture.closed);
        }
    }

    @Test
    public void anEmptyBodyIsNotAnApk() throws Exception {
        try (MockWebServer server = server()) {
            server.enqueue(new MockResponse.Builder().body("").build());
            Capture capture = new Capture();
            IOException failure = assertThrows(IOException.class,
                    () -> download(ApkRelease.MAX_BYTES).fetch(local(server, "/apk"), "1.2.3", capture, capture));
            assertTrue(failure.getMessage(), failure.getMessage().contains("incomplete"));
        }
    }

    @Test
    public void cancelDuringTheDownloadThrowsCancelled() throws Exception {
        try (MockWebServer server = server()) {
            server.enqueue(new MockResponse.Builder().body(new Buffer().write(payload(4 * 1024 * 1024))).build());
            ApkDownload download = download(ApkRelease.MAX_BYTES);
            Capture capture = new Capture();
            assertThrows(ApkDownload.Cancelled.class, () -> download.fetch(local(server, "/apk"), "1.2.3", capture,
                    (written, total) -> download.cancel()));
            assertTrue(download.isCancelled());
            assertTrue(capture.bytes.size() < 4 * 1024 * 1024);
            assertTrue(capture.closed);
        }
    }

    @Test
    public void cancelBeforeTheDownloadMakesNoRequest() throws Exception {
        try (MockWebServer server = server()) {
            ApkDownload download = download(ApkRelease.MAX_BYTES);
            download.cancel();
            Capture capture = new Capture();
            assertThrows(ApkDownload.Cancelled.class, () -> download.fetch(local(server, "/apk"), "1.2.3", capture, capture));
            assertEquals(0, server.getRequestCount());
        }
    }

    @Test
    public void aDisallowedRedirectIsRefusedBeforeItsHostIsEvenResolved() throws Exception {
        try (MockWebServer origin = server()) {
            origin.enqueue(new MockResponse.Builder().code(302)
                    .addHeader("Location", "http://disallowed.invalid:" + origin.getPort() + "/cdn").build());
            RecordingDns dns = new RecordingDns();
            OkHttpClient client = ApkDownload.client(new OkHttpClient.Builder().dns(dns).build());
            Capture capture = new Capture();
            IOException failure = assertThrows(IOException.class, () -> new ApkDownload(client, ApkRelease.MAX_BYTES, LOCALHOST)
                    .fetch(local(origin, "/apk"), "1.2.3", capture, capture));
            assertEquals("Refusing to download the update from disallowed.invalid.", failure.getMessage());
            assertEquals(1, origin.getRequestCount());
            assertFalse(dns.asked.contains("disallowed.invalid"));
            assertEquals(0, capture.opened);
        }
    }

    @Test
    public void aDisallowedFirstHopMakesNoRequest() throws Exception {
        try (MockWebServer server = server()) {
            RecordingDns dns = new RecordingDns();
            OkHttpClient client = ApkDownload.client(new OkHttpClient.Builder().dns(dns).build());
            Capture capture = new Capture();
            // The production rule refuses plain HTTP, MockWebServer's scheme.
            assertThrows(IOException.class, () -> new ApkDownload(client, ApkRelease.MAX_BYTES, ApkRelease::isAllowedUrl)
                    .fetch(local(server, "/apk"), "1.2.3", capture, capture));
            assertEquals(0, server.getRequestCount());
            assertTrue(dns.asked.isEmpty());
        }
    }

    @Test
    public void anAllowedRedirectChainIsFollowedAndBounded() throws Exception {
        byte[] apk = payload(1000);
        try (MockWebServer origin = server(); MockWebServer cdn = server()) {
            origin.enqueue(new MockResponse.Builder().code(302).addHeader("Location", "/hop").build());
            origin.enqueue(new MockResponse.Builder().code(307).addHeader("Location", local(cdn, "/cdn").toString()).build());
            cdn.enqueue(new MockResponse.Builder().body(new Buffer().write(apk)).build());
            Capture capture = new Capture();
            download(ApkRelease.MAX_BYTES).fetch(local(origin, "/apk"), "1.2.3", capture, capture);
            assertArrayEquals(apk, capture.bytes.toByteArray());
            // "/hop" resolved against the origin, then on to the CDN.
            assertEquals(2, origin.getRequestCount());
            assertEquals(1, cdn.getRequestCount());
        }
        try (MockWebServer loop = server()) {
            for (int i = 0; i <= ApkDownload.MAX_REDIRECTS; i++) {
                loop.enqueue(new MockResponse.Builder().code(302).addHeader("Location", "/again").build());
            }
            Capture capture = new Capture();
            IOException failure = assertThrows(IOException.class,
                    () -> download(ApkRelease.MAX_BYTES).fetch(local(loop, "/apk"), "1.2.3", capture, capture));
            assertTrue(failure.getMessage(), failure.getMessage().contains("too many times"));
            assertEquals(ApkDownload.MAX_REDIRECTS + 1, loop.getRequestCount());
        }
    }

    // ---- ApkInstallStatus --------------------------------------------

    @Test
    public void mapsEveryInstallerStatus() {
        assertEquals(ApkInstallStatus.Kind.CONFIRM, ApkInstallStatus.of(PackageInstaller.STATUS_PENDING_USER_ACTION, "ignored").kind);
        assertEquals(ApkInstallStatus.Kind.SUCCESS, ApkInstallStatus.of(PackageInstaller.STATUS_SUCCESS, null).kind);
        // Declining Android's confirmation is a cancel, not an error.
        ApkInstallStatus declined = ApkInstallStatus.of(PackageInstaller.STATUS_FAILURE_ABORTED,
                "INSTALL_FAILED_ABORTED: User rejected permissions");
        assertEquals(ApkInstallStatus.Kind.CANCELED, declined.kind);
        assertEquals("", declined.message);
        ApkInstallStatus verbatim = ApkInstallStatus.of(PackageInstaller.STATUS_FAILURE_CONFLICT,
                "INSTALL_FAILED_UPDATE_INCOMPATIBLE: signatures do not match");
        assertEquals(ApkInstallStatus.Kind.FAILURE, verbatim.kind);
        assertEquals("INSTALL_FAILED_UPDATE_INCOMPATIBLE: signatures do not match", verbatim.message);
        int[] failures = {PackageInstaller.STATUS_FAILURE, PackageInstaller.STATUS_FAILURE_BLOCKED,
                PackageInstaller.STATUS_FAILURE_CONFLICT, PackageInstaller.STATUS_FAILURE_INCOMPATIBLE,
                PackageInstaller.STATUS_FAILURE_INVALID, PackageInstaller.STATUS_FAILURE_STORAGE, 42};
        for (int status : failures) {
            ApkInstallStatus outcome = ApkInstallStatus.of(status, "  ");
            assertEquals(ApkInstallStatus.Kind.FAILURE, outcome.kind);
            assertTrue(outcome.message, outcome.message.startsWith("Android could not install the update ("));
        }
        assertTrue(ApkInstallStatus.of(42, null).message.contains("status 42"));
    }

    // ---- ApkUpdateMarker ---------------------------------------------

    @Test
    public void theReopenMarkerIsConsumedOnceForAFreshReplacementOfItsRelease() throws Exception {
        ApkUpdateMarker marker = new ApkUpdateMarker(temp.newFolder());
        long now = 1_000_000L;
        assertFalse(marker.consume(now, "1.5.0"));
        marker.arm(7, "1.5.0", now);
        assertTrue(marker.consume(now + ApkUpdateMarker.TTL_MS, "1.5.0"));
        assertFalse(marker.consume(now + ApkUpdateMarker.TTL_MS, "1.5.0"));
    }

    @Test
    public void theReopenMarkerRefusesAStaleOrForeignReplacementAndIsRemovedAnyway() throws Exception {
        ApkUpdateMarker marker = new ApkUpdateMarker(temp.newFolder());
        long now = 1_000_000L;
        marker.arm(7, "1.5.0", now);
        assertFalse(marker.consume(now + ApkUpdateMarker.TTL_MS + 1, "1.5.0"));
        assertFalse(marker.consume(now, "1.5.0"));
        marker.arm(7, "1.5.0", now);
        // A manual install of a different release does not claim it.
        assertFalse(marker.consume(now + 1, "1.6.0"));
        assertFalse(marker.consume(now + 1, "1.5.0"));
        marker.arm(7, "1.5.0", now);
        assertFalse(marker.consume(now - 1, "1.5.0"));
    }

    @Test
    public void theReopenMarkerIsDisarmedOnlyByItsOwnSession() throws Exception {
        File dir = temp.newFolder();
        ApkUpdateMarker marker = new ApkUpdateMarker(dir);
        long now = 1_000_000L;
        marker.arm(8, "1.5.0", now);
        assertTrue(marker.disarm(7));
        assertTrue(marker.consume(now, "1.5.0"));
        marker.arm(8, "1.5.0", now);
        assertTrue(marker.disarm(8));
        assertFalse(marker.consume(now, "1.5.0"));
        assertTrue(marker.disarm(8));
        // An unreadable marker is removed by any disarm.
        Files.write(new File(dir, "apk-update-committed").toPath(), "garbage".getBytes(StandardCharsets.UTF_8));
        assertTrue(marker.disarm(3));
        assertFalse(new File(dir, "apk-update-committed").exists());
    }

    // ---- ApkUpdateFlow -----------------------------------------------

    private static final class Events implements ApkUpdateFlow.Listener {
        final List<ApkUpdateFlow.Snapshot> seen = new ArrayList<>();

        @Override
        public void changed(ApkUpdateFlow.Snapshot snapshot) {
            seen.add(snapshot);
        }

        ApkUpdateFlow.Snapshot last() {
            return seen.get(seen.size() - 1);
        }
    }

    private static ApkInstallStatus status(int code, String message) {
        return ApkInstallStatus.of(code, message);
    }

    @Test
    public void theFlowRunsOneUpdateAtATimeAndPublishesEveryStep() {
        ApkUpdateFlow<String> flow = new ApkUpdateFlow<>();
        Events events = new Events();
        flow.listen(events);
        ApkDownload first = download(ApkRelease.MAX_BYTES);
        assertTrue(flow.start("1.5.0", first));
        assertFalse(flow.start("1.5.0", download(ApkRelease.MAX_BYTES)));
        assertSame(first, flow.download());
        assertEquals(ApkUpdateFlow.Phase.DOWNLOADING, events.last().phase);
        flow.progress(first, 10, 20);
        assertEquals(10, events.last().written);
        flow.progress(download(ApkRelease.MAX_BYTES), 15, 20);
        assertEquals(10, flow.snapshot().written);
        assertTrue(flow.committing(first, 42));
        assertNull(flow.download());
        assertEquals(ApkUpdateFlow.Phase.INSTALLING, events.last().phase);
        assertEquals(42, flow.sessionId());
        assertEquals("1.5.0", flow.version());
    }

    @Test
    public void aWaitingConfirmationIsKeptUntilTheSessionEnds() {
        ApkUpdateFlow<String> flow = new ApkUpdateFlow<>();
        Events events = new Events();
        flow.listen(events);
        ApkDownload download = download(ApkRelease.MAX_BYTES);
        flow.start("1.5.0", download);
        flow.committing(download, 42);
        assertTrue(flow.status(42, status(PackageInstaller.STATUS_PENDING_USER_ACTION, null), "confirm-intent"));
        assertEquals(ApkUpdateFlow.Phase.CONFIRM, events.last().phase);
        assertEquals("confirm-intent", flow.confirmation());
        // Home on Android's screen sends nothing; the session going away does.
        assertTrue(flow.sessionGone(42));
        assertEquals(ApkUpdateFlow.Phase.IDLE, events.last().phase);
        assertEquals(ApkUpdateFlow.Outcome.CANCELED, events.last().outcome);
        assertNull(flow.confirmation());
        assertFalse(flow.sessionGone(42));
    }

    @Test
    public void aLateStatusFromAnotherSessionChangesNothing() {
        ApkUpdateFlow<String> flow = new ApkUpdateFlow<>();
        ApkDownload download = download(ApkRelease.MAX_BYTES);
        flow.start("1.5.0", download);
        flow.committing(download, 42);
        assertFalse(flow.status(41, status(PackageInstaller.STATUS_FAILURE, "old failure"), null));
        assertFalse(flow.status(ApkUpdateFlow.NO_SESSION, status(PackageInstaller.STATUS_FAILURE, "no id"), null));
        assertFalse(flow.sessionGone(41));
        assertEquals(ApkUpdateFlow.Phase.INSTALLING, flow.snapshot().phase);
        assertEquals(42, flow.sessionId());
    }

    @Test
    public void installerOutcomesEndTheFlowAsTheyShould() {
        int[][] cases = {
            {PackageInstaller.STATUS_FAILURE_ABORTED, ApkUpdateFlow.Outcome.CANCELED.ordinal()},
            {PackageInstaller.STATUS_FAILURE_CONFLICT, ApkUpdateFlow.Outcome.FAILED.ordinal()},
            {PackageInstaller.STATUS_SUCCESS, ApkUpdateFlow.Outcome.NONE.ordinal()},
        };
        for (int[] c : cases) {
            ApkUpdateFlow<String> flow = new ApkUpdateFlow<>();
            Events events = new Events();
            flow.listen(events);
            ApkDownload download = download(ApkRelease.MAX_BYTES);
            flow.start("1.5.0", download);
            flow.committing(download, 42);
            assertTrue(flow.status(42, status(c[0], "signatures do not match"), null));
            assertEquals(ApkUpdateFlow.Phase.IDLE, events.last().phase);
            assertEquals(ApkUpdateFlow.Outcome.values()[c[1]], events.last().outcome);
            assertEquals("1.5.0", events.last().version);
            assertEquals(ApkUpdateFlow.NO_SESSION, flow.sessionId());
            assertTrue(flow.start("1.5.0", download(ApkRelease.MAX_BYTES)));
        }
        ApkUpdateFlow<String> flow = new ApkUpdateFlow<>();
        Events events = new Events();
        flow.listen(events);
        ApkDownload download = download(ApkRelease.MAX_BYTES);
        flow.start("1.5.0", download);
        flow.committing(download, 42);
        flow.status(42, status(PackageInstaller.STATUS_FAILURE_CONFLICT, "signatures do not match"), null);
        assertEquals("signatures do not match", events.last().message);
        // A confirmation request with no screen to show cannot strand the card.
        flow.start("1.5.0", download);
        flow.committing(download, 43);
        flow.status(43, status(PackageInstaller.STATUS_PENDING_USER_ACTION, null), null);
        assertEquals(ApkUpdateFlow.Outcome.FAILED, events.last().outcome);
    }

    @Test
    public void cancelEndsADownloadOrAWaitingConfirmationButNotAnInstall() {
        ApkUpdateFlow<String> flow = new ApkUpdateFlow<>();
        Events events = new Events();
        flow.listen(events);
        ApkDownload download = download(ApkRelease.MAX_BYTES);
        flow.start("1.5.0", download);
        assertEquals(ApkUpdateFlow.NO_SESSION, flow.cancelConfirmation());
        flow.ended(download, ApkUpdateFlow.Outcome.CANCELED, "");
        assertEquals(ApkUpdateFlow.Outcome.CANCELED, events.last().outcome);
        // A cancelled download can no longer commit.
        assertFalse(flow.committing(download, 42));
        ApkDownload next = download(ApkRelease.MAX_BYTES);
        flow.start("1.5.0", next);
        flow.committing(next, 42);
        assertEquals(ApkUpdateFlow.NO_SESSION, flow.cancelConfirmation());
        flow.status(42, status(PackageInstaller.STATUS_PENDING_USER_ACTION, null), "confirm-intent");
        assertEquals(42, flow.cancelConfirmation());
        assertEquals(ApkUpdateFlow.Phase.IDLE, events.last().phase);
        assertEquals(ApkUpdateFlow.Outcome.CANCELED, events.last().outcome);
        // A download failure is published with its words.
        ApkDownload failing = download(ApkRelease.MAX_BYTES);
        flow.start("1.5.0", failing);
        flow.ended(failing, ApkUpdateFlow.Outcome.FAILED, "No Android APK was published for version 1.5.0.");
        assertEquals("No Android APK was published for version 1.5.0.", events.last().message);
        flow.unlisten(events);
        int before = events.seen.size();
        flow.start("1.5.0", failing);
        assertEquals(before, events.seen.size());
    }
}
