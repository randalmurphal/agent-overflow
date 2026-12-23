package dev.agentoverflow.app.update;

import java.io.File;
import java.io.IOException;
import java.nio.file.Files;
import java.nio.file.StandardCopyOption;
import java.util.function.Predicate;

import okhttp3.HttpUrl;

/** One private, disposable APK. All access runs on the plugin's serial executor. */
final class ApkCache {
    private final File ready;
    private final File partial;

    ApkCache(File directory) {
        ready = new File(directory, "update.apk");
        partial = new File(directory, "update.part.apk");
    }

    void clear() throws IOException {
        Files.deleteIfExists(partial.toPath());
        Files.deleteIfExists(ready.toPath());
    }

    File prepare(ApkDownload download, HttpUrl url, String version, Predicate<File> matches,
            ApkDownload.Progress progress) throws IOException {
        if (ready.isFile() && matches.test(ready)) return ready;
        clear();
        try {
            download.fetch(url, version, total -> Files.newOutputStream(partial.toPath()), progress);
            if (download.isCancelled()) throw new ApkDownload.Cancelled();
            if (!matches.test(partial)) {
                throw new IOException("The downloaded APK does not match the requested app and build.");
            }
            Files.move(partial.toPath(), ready.toPath(), StandardCopyOption.ATOMIC_MOVE);
            return ready;
        } finally {
            Files.deleteIfExists(partial.toPath());
        }
    }
}
