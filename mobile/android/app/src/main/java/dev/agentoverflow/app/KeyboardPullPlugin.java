package dev.agentoverflow.app;

import android.animation.Animator;
import android.animation.AnimatorListenerAdapter;
import android.animation.ValueAnimator;
import android.graphics.Insets;
import android.os.Build;
import android.os.CancellationSignal;
import android.view.View;
import android.view.WindowInsets;
import android.view.WindowInsetsAnimationControlListener;
import android.view.WindowInsetsAnimationController;

import androidx.annotation.RequiresApi;

import com.getcapacitor.Plugin;
import com.getcapacitor.PluginCall;
import com.getcapacitor.PluginMethod;
import com.getcapacitor.annotation.CapacitorPlugin;

/** The timeline owns the gesture. Only the shell can move the system IME. */
@CapacitorPlugin(name = "KeyboardPull")
public class KeyboardPullPlugin extends Plugin {
    private Pull pull;

    @PluginMethod
    public void move(PluginCall call) {
        int pixels = call.getInt("pixels", 0);
        getActivity().runOnUiThread(() -> {
            if (Build.VERSION.SDK_INT >= 30) {
                if (pull == null) {
                    pull = new Pull();
                    pull.start(getBridge().getWebView());
                }
                pull.move(pixels);
            }
            call.resolve();
        });
    }

    @PluginMethod
    public void finish(PluginCall call) {
        getActivity().runOnUiThread(() -> {
            release(call.getBoolean("hide", false), call.getInt("duration", 0), call::resolve);
        });
    }

    @Override
    protected void handleOnPause() {
        release(false, 0, () -> {});
    }

    private void release(boolean hide, int duration, Runnable done) {
        if (Build.VERSION.SDK_INT >= 30 && pull != null) {
            pull.finish(hide, duration, done);
            pull = null;
        } else {
            done.run();
        }
    }

    // The grant is asynchronous. Remember the latest distance while waiting,
    // and never request control again after Android cancels this gesture.
    @RequiresApi(30)
    private static final class Pull implements WindowInsetsAnimationControlListener {
        private final CancellationSignal signal = new CancellationSignal();
        private WindowInsetsAnimationController controller;
        private int distance;

        void start(View view) {
            var insets = view.getRootWindowInsets();
            var window = view.getWindowInsetsController();
            if (window != null && insets != null && insets.isVisible(WindowInsets.Type.ime())) {
                window.controlWindowInsetsAnimation(WindowInsets.Type.ime(), -1, null, signal, this);
            }
        }

        void move(int pixels) {
            distance = pixels;
            if (controller == null || !controller.isReady()) return;
            int shown = controller.getShownStateInsets().bottom;
            int hidden = controller.getHiddenStateInsets().bottom;
            if (shown <= hidden) return;
            int bottom = Math.max(hidden, shown - Math.max(0, distance));
            float progress = (shown - bottom) / (float) (shown - hidden);
            controller.setInsetsAndAlpha(Insets.of(0, 0, 0, bottom), 1f, progress);
        }

        void finish(boolean hide, int duration, Runnable done) {
            if (controller == null || !controller.isReady()) {
                signal.cancel();
                done.run();
                return;
            }
            int travel = controller.getShownStateInsets().bottom - controller.getHiddenStateInsets().bottom;
            ValueAnimator settle = ValueAnimator.ofInt(distance, hide ? travel : 0);
            settle.setDuration(Math.min(300, Math.max(0, duration)));
            settle.addUpdateListener(frame -> move((int) frame.getAnimatedValue()));
            settle.addListener(new AnimatorListenerAdapter() {
                @Override
                public void onAnimationEnd(Animator animation) {
                    if (controller != null && controller.isReady()) controller.finish(!hide);
                    done.run();
                }
            });
            settle.start();
        }

        @Override
        public void onReady(WindowInsetsAnimationController control, int types) {
            controller = control;
            move(distance);
        }

        @Override
        public void onCancelled(WindowInsetsAnimationController control) {
            controller = null;
        }

        @Override
        public void onFinished(WindowInsetsAnimationController control) {
            controller = null;
        }
    }
}
