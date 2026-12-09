package dev.agentoverflow.app.update;

import java.util.Locale;
import java.util.regex.Pattern;

import okhttp3.HttpUrl;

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

    /** A release APK is ~10 MB; this bounds a hostile or broken response. */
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
