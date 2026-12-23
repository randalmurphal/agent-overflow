package dev.agentoverflow.app.update;

import java.io.IOException;
import java.util.Locale;
import java.util.concurrent.TimeUnit;
import java.util.regex.Matcher;
import java.util.regex.Pattern;

import org.json.JSONArray;
import org.json.JSONException;
import org.json.JSONObject;

import okhttp3.HttpUrl;
import okhttp3.OkHttpClient;
import okhttp3.Request;
import okhttp3.Response;

/**
 * Where a released APK is published, and the only place this shell may
 * download one from.
 *
 * <p>The page names a release VERSION, never a URL: a paired computer's
 * hello is the trigger (it advertises the {@code shellBuild} released with
 * its {@code bundleVersion}), and neither it nor the page chooses the host.
 * The URL is built here from the repository the desktop updater uses
 * ({@code internal/appupdate.ReleaseRepository}; a root Go test pins the two
 * spellings and the asset name the release workflow publishes).
 *
 * <p>Integrity is Android's: {@code PackageInstaller} refuses an APK whose
 * signing certificate differs from the installed app's, one that fails APK
 * Signature Scheme verification, and any lower {@code versionCode}. This
 * class keeps the transport honest (HTTPS to GitHub's release hosts only)
 * and bounds what a download may cost.
 */
public final class ApkRelease {
    /** The GitHub repository releases are published from. */
    static final String REPOSITORY = "randalmurphal/agent-overflow";

    /** The release asset the Android build job uploads. */
    static final String ASSET = "agent-overflow-android.apk";

    /** Bound the cost of a hostile or broken response. */
    static final long MAX_BYTES = 256L * 1024 * 1024;

    /**
     * A published release: plain {@code MAJOR.MINOR.PATCH}. A prerelease or
     * build-metadata version is a development build with no published APK,
     * and refusing it here keeps a version from shaping the URL path.
     */
    private static final Pattern RELEASE = Pattern.compile("(0|[1-9][0-9]{0,8})\\.(0|[1-9][0-9]{0,8})\\.(0|[1-9][0-9]{0,8})");

    private ApkRelease() {}

    /** Whether {@code version} names a published release. */
    static boolean isRelease(String version) {
        return version != null && RELEASE.matcher(version).matches();
    }

    private static final Pattern MAIN_ASSET = Pattern.compile("agent-overflow-android-([1-9][0-9]{0,9})\\.apk");

    /** Metadata has a separate fixed host. Never follow a URL supplied by the response. */
    static int latestMain(OkHttpClient client) throws IOException, JSONException {
        Request request = new Request.Builder()
                .url("https://api.github.com/repos/" + REPOSITORY + "/releases/tags/android-main").build();
        try (Response response = client.newBuilder().callTimeout(15, TimeUnit.SECONDS).build()
                .newCall(request).execute()) {
            if (response.code() == 404) return 0;
            if (!response.isSuccessful()) throw new IOException("GitHub answered HTTP " + response.code());
            if (response.body().source().request(128 * 1024 + 1)) {
                throw new IOException("The Android release metadata is too large.");
            }
            JSONObject release = new JSONObject(response.body().string());
            if (!release.getBoolean("prerelease") || release.getBoolean("draft")
                    || !"android-main".equals(release.getString("tag_name"))) return 0;
            JSONArray assets = release.getJSONArray("assets");
            int latest = 0;
            for (int i = 0; i < assets.length(); i++) {
                JSONObject asset = assets.getJSONObject(i);
                Matcher match = MAIN_ASSET.matcher(asset.optString("name"));
                if ("uploaded".equals(asset.optString("state")) && match.matches()) {
                    long code = Long.parseLong(match.group(1));
                    if (code > latest && code <= Integer.MAX_VALUE) latest = (int) code;
                }
            }
            return latest;
        }
    }

    static HttpUrl downloadUrl(String version, int code) {
        if (code > 0 && ("main." + code).equals(version)) {
            return HttpUrl.get("https://github.com/" + REPOSITORY
                    + "/releases/download/android-main/agent-overflow-android-" + code + ".apk");
        }
        return downloadUrl(version);
    }

    /** The download URL for release {@code version}. */
    static HttpUrl downloadUrl(String version) {
        if (!isRelease(version)) {
            throw new IllegalArgumentException("\"" + version + "\" is not a published Agent Overflow release.");
        }
        return HttpUrl.get("https://github.com/" + REPOSITORY + "/releases/download/v" + version + "/" + ASSET);
    }

    /** {@link #allowedHop} for a whole URL. */
    static boolean isAllowedUrl(HttpUrl url) {
        return url != null && allowedHop(url.scheme(), url.host());
    }

    /**
     * Whether one request hop, the first or any redirect, may be made.
     * GitHub answers the release URL with a redirect to its asset CDN, so
     * the allowlist is github.com and the {@code githubusercontent.com}
     * hosts, over HTTPS only.
     */
    static boolean allowedHop(String scheme, String host) {
        if (!"https".equals(scheme) || host == null) {
            return false;
        }
        String name = host.toLowerCase(Locale.ROOT);
        return name.equals("github.com") || name.endsWith(".githubusercontent.com");
    }
}
