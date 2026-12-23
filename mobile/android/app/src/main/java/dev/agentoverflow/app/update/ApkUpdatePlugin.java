package dev.agentoverflow.app.update;

import android.app.Activity;
import android.content.ActivityNotFoundException;
import android.content.Context;
import android.content.Intent;
import android.content.pm.PackageInfo;
import android.content.pm.PackageInstaller;
import android.content.pm.PackageManager;
import android.net.Uri;
import android.os.Build;
import android.provider.Settings;
import android.util.Log;

import androidx.activity.result.ActivityResult;
import androidx.core.app.NotificationManagerCompat;

import com.getcapacitor.JSObject;
import com.getcapacitor.Plugin;
import com.getcapacitor.PluginCall;
import com.getcapacitor.PluginMethod;
import com.getcapacitor.annotation.ActivityCallback;
import com.getcapacitor.annotation.CapacitorPlugin;

import org.json.JSONException;

import java.io.File;
import java.io.IOException;
import java.io.OutputStream;
import java.nio.file.Files;
import java.util.concurrent.ExecutorService;
import java.util.concurrent.Executors;

import dev.agentoverflow.app.BundlePlugin;
import okhttp3.HttpUrl;
import okhttp3.OkHttpClient;

/**
 * In-app APK updates for the sideloaded shell
 * ({@code frontend/src/lib/native/apkUpdate.ts}).
 *
 * <p><b>Trust boundary.</b> The page names a version and build.
 * Preparation can run automatically. Installation requires a tap. This
 * plugin decides everything else: the URL ({@link ApkRelease}), the
 * transport, the size bound and the install. {@code install} and
 * {@code confirmInstall} run only while this Activity is resumed, so page
 * code running in the background cannot start an install that restarts the
 * app out from under the person. Integrity is the platform's: the session is
 * restricted to this package ({@code setAppPackageName}), and
 * {@code PackageInstaller} verifies the APK signature, requires the installed
 * app's signing key and refuses a lower {@code versionCode}.
 *
 * <p>On Android 12+ the session asks for {@code USER_ACTION_NOT_REQUIRED}:
 * Android installs silently when its conditions hold (this app is the
 * installer of record and holds {@code UPDATE_PACKAGES_WITHOUT_USER_ACTION})
 * and otherwise reports {@code STATUS_PENDING_USER_ACTION}, which the card
 * turns into "Confirm update" ({@link ApkInstallReceiver}).
 *
 * <p>The APK is cached privately and copied to a session only on install; its bytes never
 * cross the Capacitor bridge. All state is the process-scoped {@link #FLOW}:
 * one update at a time, published to the page as {@code state} events
 * (phase, version, progress, and how a flow ended), so a reloaded page or a
 * recreated Activity reads what is really in flight.
 */
@CapacitorPlugin(name = "ApkUpdate")
public class ApkUpdatePlugin extends Plugin {

    static final ApkUpdateFlow<Intent> FLOW = new ApkUpdateFlow<>();

    private static final ExecutorService IO = Executors.newSingleThreadExecutor();
    private static OkHttpClient client;
    /** The plugin whose Activity is resumed, or null. */
    private static volatile ApkUpdatePlugin resumed;

    private final ApkUpdateFlow.Listener listener = this::emit;

    @Override
    public void load() {
        FLOW.listen(listener);
        // The app is open again, so the "tap to open" notice has done its job.
        NotificationManagerCompat.from(getContext()).cancel(PackageReplacedReceiver.TAG, 0);
    }

    @Override
    protected void handleOnResume() {
        super.handleOnResume();
        resumed = this;
        reconcile();
    }

    @Override
    protected void handleOnPause() {
        if (resumed == this) {
            resumed = null;
        }
        super.handleOnPause();
    }

    @Override
    protected void handleOnDestroy() {
        if (resumed == this) {
            resumed = null;
        }
        FLOW.unlisten(listener);
        // No download continues without the app: an install is only ever
        // committed from a tap in a running app.
        ApkDownload download = FLOW.download();
        if (download != null) {
            download.cancel();
        }
        super.handleOnDestroy();
    }

    /** What is installed, whether installs are allowed, and what is in flight. */
    @PluginMethod
    public void state(PluginCall call) {
        reconcile();
        JSObject answer = snapshot(FLOW.snapshot());
        answer.put("canPrepare", true);
        answer.put("versionCode", BundlePlugin.versionCode(getContext()));
        answer.put("versionName", versionName(getContext()));
        answer.put("canRequestInstalls", canRequestInstalls());
        call.resolve(answer);
    }

    /**
     * Open Android's "Install unknown apps" screen for this app and answer,
     * once the person comes back, whether installs are now allowed.
     */
    @PluginMethod
    public void openInstallSettings(PluginCall call) {
        Intent intent = new Intent(Settings.ACTION_MANAGE_UNKNOWN_APP_SOURCES,
                Uri.parse("package:" + getContext().getPackageName()));
        try {
            startActivityForResult(call, intent, "installSettingsClosed");
        } catch (RuntimeException unavailable) {
            call.reject("Android could not open the install permission screen: " + unavailable.getMessage());
        }
    }

    @ActivityCallback
    private void installSettingsClosed(PluginCall call, ActivityResult result) {
        if (call == null) {
            return;
        }
        JSObject answer = new JSObject();
        answer.put("canRequestInstalls", canRequestInstalls());
        call.resolve(answer);
    }

    @PluginMethod
    public void mainBuild(PluginCall call) {
        IO.execute(() -> {
            try {
                JSObject answer = new JSObject();
                answer.put("versionCode", ApkRelease.latestMain(client()));
                call.resolve(answer);
            } catch (IOException | JSONException | RuntimeException failure) {
                call.reject("Could not check Android builds: " + failure.getMessage());
            }
        });
    }

    @PluginMethod
    public void prepare(PluginCall call) {
        begin(call, true);
    }

    @PluginMethod
    public void install(PluginCall call) {
        begin(call, false);
    }

    private void begin(PluginCall call, boolean prepareOnly) {
        String version = call.getString("version", "");
        int code = call.getInt("versionCode", 0);
        HttpUrl url;
        try {
            url = ApkRelease.downloadUrl(version, code);
        } catch (IllegalArgumentException invalid) {
            call.reject(invalid.getMessage(), "invalid-version");
            return;
        }
        long installed = BundlePlugin.versionCode(getContext());
        // Earlier web bundles pass only the stable version on a tap.
        boolean legacy = !prepareOnly && !call.getData().has("versionCode") && ApkRelease.isRelease(version);
        if (installed <= 0 || (!legacy && code <= installed)) {
            call.reject("The requested phone build is not newer.", "invalid-version");
            return;
        }
        if (!prepareOnly && resumed != this) {
            call.reject("Open Agent Overflow to update it.", "not-foreground");
            return;
        }
        if (!prepareOnly && !canRequestInstalls()) {
            call.reject("Allow Agent Overflow to install apps first.", "permission-needed");
            return;
        }
        ApkDownload download = new ApkDownload(client(), ApkRelease.MAX_BYTES, ApkRelease::isAllowedUrl);
        if (!FLOW.start(version, download)) {
            call.reject("An update is already in progress.", "busy");
            return;
        }
        Context context = getContext().getApplicationContext();
        try {
            IO.execute(() -> run(context, call, version, code, installed, url, download, prepareOnly));
        } catch (RuntimeException rejected) {
            String message = "The update could not start: " + rejected.getMessage();
            FLOW.ended(download, prepareOnly ? ApkUpdateFlow.Outcome.NONE : ApkUpdateFlow.Outcome.FAILED, message);
            call.reject(message);
        }
    }

    /** Show Android's confirmation screen again for the waiting session. */
    @PluginMethod
    public void confirmInstall(PluginCall call) {
        if (resumed != this) {
            call.reject("Open Agent Overflow to confirm the update.", "not-foreground");
            return;
        }
        if (FLOW.confirmation() == null) {
            call.reject("No update is waiting for confirmation.", "not-waiting");
            return;
        }
        Activity activity = getActivity();
        activity.runOnUiThread(() -> {
            String failure = launchConfirmation(activity);
            if (failure == null) {
                call.resolve();
            } else {
                call.reject(failure);
            }
        });
    }

    /**
     * Cancel a download, or abandon a session waiting on Android's
     * confirmation. A session Android is already installing cannot be.
     */
    @PluginMethod
    public void cancel(PluginCall call) {
        boolean cancelled = false;
        ApkDownload download = FLOW.download();
        if (download != null) {
            download.cancel();
            cancelled = true;
        } else {
            int sessionId = FLOW.cancelConfirmation();
            if (sessionId != ApkUpdateFlow.NO_SESSION) {
                cancelled = true;
                try {
                    getContext().getPackageManager().getPackageInstaller().abandonSession(sessionId);
                } catch (RuntimeException gone) {
                    Log.w("ApkUpdate", "could not abandon update session " + sessionId, gone);
                }
                disarm(getContext(), sessionId);
            }
        }
        JSObject answer = new JSObject();
        answer.put("cancelled", cancelled);
        call.resolve(answer);
    }

    /** Called by {@link ApkInstallReceiver} once a confirmation is waiting. */
    static void confirmIfResumed() {
        ApkUpdatePlugin plugin = resumed;
        Activity activity = plugin == null ? null : plugin.getActivity();
        if (activity == null) {
            return;
        }
        String failure = launchConfirmation(activity);
        if (failure != null) {
            Log.w("ApkUpdate", failure);
        }
    }

    /** Launch the waiting confirmation from a resumed Activity. Answers the failure, or null. */
    private static String launchConfirmation(Activity activity) {
        Intent confirmation = FLOW.confirmation();
        if (confirmation == null) {
            return "No update is waiting for confirmation.";
        }
        try {
            // The marker's freshness counts from the person's confirmation.
            new ApkUpdateMarker(activity.getNoBackupFilesDir()).arm(FLOW.sessionId(), FLOW.version(), System.currentTimeMillis());
            activity.startActivity(confirmation);
            return null;
        } catch (ActivityNotFoundException | SecurityException | IOException refused) {
            return "Android could not show the update confirmation: " + refused.getMessage();
        }
    }

    @SuppressWarnings("deprecation")
    static boolean matches(Context context, File apk, String version, int code, long installed) {
        PackageInfo info = context.getPackageManager().getPackageArchiveInfo(apk.getPath(), 0);
        if (info == null || !context.getPackageName().equals(info.packageName)
                || !version.equals(info.versionName)) return false;
        long actual = Build.VERSION.SDK_INT >= 28 ? info.getLongVersionCode() : info.versionCode;
        return actual > installed && (code == 0 || actual == code);
    }

    private void run(Context context, PluginCall call, String version, int code, long installed,
            HttpUrl url, ApkDownload download, boolean prepareOnly) {
        PackageInstaller installer = context.getPackageManager().getPackageInstaller();
        int sessionId = ApkUpdateFlow.NO_SESSION;
        boolean committed = false;
        try {
            File apk = new ApkCache(context.getCacheDir()).prepare(download, url, version,
                    file -> matches(context, file, version, code, installed),
                    (written, total) -> FLOW.progress(download, written, total));
            if (download.isCancelled()) throw new ApkDownload.Cancelled();
            if (prepareOnly) {
                FLOW.ended(download, ApkUpdateFlow.Outcome.NONE, "");
                call.resolve();
                return;
            }
            sessionId = installer.createSession(params(context, apk.length()));
            try (PackageInstaller.Session session = installer.openSession(sessionId)) {
                try (OutputStream out = session.openWrite("base.apk", 0, -1)) {
                    Files.copy(apk.toPath(), out);
                    session.fsync(out);
                }
                if (download.isCancelled() || !FLOW.committing(download, sessionId)) {
                    throw new ApkDownload.Cancelled();
                }
                new ApkUpdateMarker(context.getNoBackupFilesDir()).arm(sessionId, version, System.currentTimeMillis());
                session.commit(ApkInstallReceiver.statusIntent(context, sessionId).getIntentSender());
                committed = true;
            }
            call.resolve();
        } catch (ApkDownload.Cancelled cancelled) {
            FLOW.ended(download, ApkUpdateFlow.Outcome.CANCELED, "");
            call.reject(cancelled.getMessage(), "cancelled");
        } catch (IOException | RuntimeException failure) {
            String message = failure.getMessage() == null ? "The update failed." : failure.getMessage();
            // Whichever applies: the download, or a session that never committed.
            FLOW.ended(download, prepareOnly ? ApkUpdateFlow.Outcome.NONE : ApkUpdateFlow.Outcome.FAILED, message);
            if (FLOW.endSession(sessionId, ApkUpdateFlow.Outcome.FAILED, message)) {
                disarm(context, sessionId);
            }
            call.reject(message);
        } finally {
            if (!committed && sessionId != ApkUpdateFlow.NO_SESSION) {
                try {
                    installer.abandonSession(sessionId);
                } catch (RuntimeException gone) {
                    Log.w("ApkUpdate", "could not abandon update session " + sessionId, gone);
                }
            }
        }
    }

    /**
     * End the flow when its session no longer exists: the person left
     * Android's confirmation with Home and it was cleaned up, or Android
     * dropped it. Without this the card would wait on it forever.
     */
    private void reconcile() {
        int sessionId = FLOW.sessionId();
        if (sessionId == ApkUpdateFlow.NO_SESSION) {
            return;
        }
        PackageInstaller installer = getContext().getPackageManager().getPackageInstaller();
        if (installer.getSessionInfo(sessionId) == null && FLOW.sessionGone(sessionId)) {
            disarm(getContext(), sessionId);
        }
    }

    private void emit(ApkUpdateFlow.Snapshot snapshot) {
        notifyListeners("state", snapshot(snapshot));
    }

    private static JSObject snapshot(ApkUpdateFlow.Snapshot snapshot) {
        JSObject event = new JSObject();
        event.put("phase", snapshot.phase.wire);
        event.put("version", snapshot.version);
        event.put("written", snapshot.written);
        event.put("total", snapshot.total);
        event.put("outcome", snapshot.outcome.wire);
        event.put("message", snapshot.message);
        return event;
    }

    private static void disarm(Context context, int sessionId) {
        if (!new ApkUpdateMarker(context.getNoBackupFilesDir()).disarm(sessionId)) {
            Log.w("ApkUpdate", "could not clear the pending update marker");
        }
    }

    private static synchronized OkHttpClient client() {
        if (client == null) {
            client = ApkDownload.client(new OkHttpClient());
        }
        return client;
    }

    private static PackageInstaller.SessionParams params(Context context, long total) {
        PackageInstaller.SessionParams params = new PackageInstaller.SessionParams(
                PackageInstaller.SessionParams.MODE_FULL_INSTALL);
        // A session for this package only: an APK naming any other package
        // is refused by the installer.
        params.setAppPackageName(context.getPackageName());
        params.setInstallReason(PackageManager.INSTALL_REASON_USER);
        if (total > 0) {
            params.setSize(total);
        }
        if (Build.VERSION.SDK_INT >= Build.VERSION_CODES.S) {
            // Silent when Android's conditions hold; otherwise Android
            // reports PENDING_USER_ACTION and the person confirms.
            params.setRequireUserAction(PackageInstaller.SessionParams.USER_ACTION_NOT_REQUIRED);
        }
        return params;
    }

    private boolean canRequestInstalls() {
        try {
            return getContext().getPackageManager().canRequestPackageInstalls();
        } catch (RuntimeException unavailable) {
            return false;
        }
    }

    @SuppressWarnings("deprecation")
    static String versionName(Context context) {
        try {
            PackageInfo info = context.getPackageManager().getPackageInfo(context.getPackageName(), 0);
            return info.versionName == null ? "" : info.versionName;
        } catch (PackageManager.NameNotFoundException | RuntimeException unavailable) {
            return "";
        }
    }
}
