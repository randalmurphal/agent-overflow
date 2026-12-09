package dev.agentoverflow.app.update;

import java.io.IOException;
import java.io.InputStream;
import java.io.OutputStream;
import java.util.concurrent.TimeUnit;
import java.util.function.Predicate;

import okhttp3.Call;
import okhttp3.HttpUrl;
import okhttp3.OkHttpClient;
import okhttp3.Request;
import okhttp3.Response;
import okhttp3.ResponseBody;

/**
 * One APK download, streamed into a sink the caller opens once the
 * response is known to be good (a {@code PackageInstaller} session in the
 * app, a byte buffer in tests). The bytes never cross the Capacitor bridge
 * and are never held whole in memory.
 *
 * <p>Redirects are followed here, not by OkHttp: GitHub answers a release
 * URL with a redirect to its asset CDN, and every hop is checked against
 * the allowlist BEFORE a request is built for it, so a disallowed host is
 * never resolved or connected to.
 *
 * <p>Cancellable from another thread: {@link #cancel()} cancels the call,
 * the read loop observes it, and {@link #fetch} throws {@link Cancelled},
 * after which the caller abandons whatever its sink wrote.
 */
final class ApkDownload {

    /** Progress, at most once per {@link #MIN_STEP} bytes or 1%, and once at the end. */
    interface Progress {
        void update(long written, long total);
    }

    /** Where the bytes go. {@code total} is -1 when the server named none. */
    interface Sink {
        OutputStream open(long total) throws IOException;
    }

    /** The person cancelled; nothing written may be used. */
    static final class Cancelled extends IOException {
        Cancelled() {
            super("The update download was cancelled.");
        }
    }

    /** A refusal this class words itself; shown as it is. */
    static final class Refused extends IOException {
        Refused(String message) {
            super(message);
        }
    }

    static final int MAX_REDIRECTS = 5;
    private static final int CHUNK = 64 * 1024;
    private static final long MIN_STEP = 256 * 1024;

    private final OkHttpClient client;
    private final long maxBytes;
    private final Predicate<HttpUrl> allowed;
    private volatile boolean cancelled;
    private volatile Call call;

    ApkDownload(OkHttpClient client, long maxBytes, Predicate<HttpUrl> allowed) {
        this.client = client;
        this.maxBytes = maxBytes;
        this.allowed = allowed;
    }

    /** The production client: OkHttp follows no redirect on its own. */
    static OkHttpClient client(OkHttpClient base) {
        return base.newBuilder()
                .followRedirects(false)
                .followSslRedirects(false)
                .connectTimeout(30, TimeUnit.SECONDS)
                .readTimeout(60, TimeUnit.SECONDS)
                .build();
    }

    void cancel() {
        cancelled = true;
        Call current = call;
        if (current != null) {
            current.cancel();
        }
    }

    boolean isCancelled() {
        return cancelled;
    }

    /** Stream release {@code version}'s APK from {@code url} into {@code sink}. Returns bytes written. */
    long fetch(HttpUrl url, String version, Sink sink, Progress progress) throws IOException {
        try {
            return follow(url, version, sink, progress);
        } catch (Cancelled | Refused worded) {
            throw worded;
        } catch (IOException failure) {
            // A cancelled call surfaces as an arbitrary socket error; the
            // person's cancel is the cause that matters.
            if (cancelled) {
                throw new Cancelled();
            }
            throw new IOException("The update could not be downloaded: " + failure.getMessage(), failure);
        } finally {
            call = null;
        }
    }

    private long follow(HttpUrl first, String version, Sink sink, Progress progress) throws IOException {
        HttpUrl url = first;
        for (int hop = 0; hop <= MAX_REDIRECTS; hop++) {
            if (!allowed.test(url)) {
                throw new Refused("Refusing to download the update from " + url.host() + ".");
            }
            Call current = client.newCall(new Request.Builder().url(url).build());
            call = current;
            if (cancelled) {
                throw new Cancelled();
            }
            try (Response response = current.execute()) {
                if (response.isRedirect()) {
                    String location = response.header("Location");
                    HttpUrl next = location == null ? null : url.resolve(location);
                    if (next == null) {
                        throw new Refused("GitHub redirected the Android APK of version " + version + " nowhere.");
                    }
                    url = next;
                    continue;
                }
                return stream(response, version, sink, progress);
            }
        }
        throw new Refused("GitHub redirected the Android APK of version " + version + " too many times.");
    }

    private long stream(Response response, String version, Sink sink, Progress progress) throws IOException {
        if (response.code() == 404) {
            throw new Refused("No Android APK was published for version " + version + ".");
        }
        if (!response.isSuccessful()) {
            throw new Refused("GitHub answered HTTP " + response.code() + " for the Android APK of version " + version + ".");
        }
        ResponseBody body = response.body();
        long total = body.contentLength();
        if (total > maxBytes) {
            throw new Refused(tooLarge(version));
        }
        long step = Math.max(MIN_STEP, total > 0 ? total / 100 : 0);
        long written = 0;
        long reported = 0;
        byte[] buffer = new byte[CHUNK];
        OutputStream opened;
        try {
            opened = sink.open(total);
        } catch (IOException refused) {
            throw new Refused("Android could not start the update: " + refused.getMessage());
        }
        try (InputStream in = body.byteStream(); OutputStream out = opened) {
            int read;
            while ((read = in.read(buffer)) != -1) {
                if (cancelled) {
                    throw new Cancelled();
                }
                written += read;
                if (written > maxBytes) {
                    throw new Refused(tooLarge(version));
                }
                out.write(buffer, 0, read);
                if (written - reported >= step) {
                    reported = written;
                    progress.update(written, total);
                }
            }
            if (cancelled) {
                throw new Cancelled();
            }
            if (written == 0 || (total > 0 && written != total)) {
                throw new Refused("The Android APK for version " + version + " arrived incomplete.");
            }
            out.flush();
        }
        if (reported != written) {
            progress.update(written, total);
        }
        return written;
    }

    private String tooLarge(String version) {
        return "The Android APK for version " + version + " is larger than " + (maxBytes / (1024 * 1024)) + " MiB.";
    }
}
