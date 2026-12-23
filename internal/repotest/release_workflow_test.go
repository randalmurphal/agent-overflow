package repotest

import (
	"archive/zip"
	"encoding/json"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"testing"

	"agent-overflow/internal/appupdate"
	"agent-overflow/internal/testutil/mockexec"
	"agent-overflow/internal/testutil/reporoot"

	"go.yaml.in/yaml/v3"
)

func TestPackageManagerPinsMatchAcrossBuildRoots(t *testing.T) {
	var want string
	for _, path := range []string{"frontend/package.json", "package.json", "mobile/package.json", "e2e/package.json"} {
		body, err := os.ReadFile(reporoot.Path(t, path))
		if err != nil {
			t.Fatal(err)
		}
		var pkg struct{ PackageManager string }
		if err := json.Unmarshal(body, &pkg); err != nil {
			t.Fatal(err)
		}
		if !strings.HasPrefix(pkg.PackageManager, "pnpm@") {
			t.Fatalf("%s must pin pnpm, which switches versions before applying --dir", path)
		}
		if want == "" {
			want = pkg.PackageManager
		} else if pkg.PackageManager != want {
			t.Errorf("%s package manager differs from frontend/package.json", path)
		}
	}
}

// Framework symlinks are part of a signed app bundle. Following them while
// archiving changes the installed bundle even though every binary was signed.
func TestDarwinReleasePackagingPreservesFrameworkLinks(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Darwin archives are built on Unix")
	}
	zipTool, err := exec.LookPath("zip")
	if err != nil {
		t.Skip("release packaging requires zip")
	}
	for _, source := range []string{"scripts/build-release.sh", ".github/workflows/release-build.yml"} {
		t.Run(source, func(t *testing.T) {
			body, err := os.ReadFile(reporoot.Path(t, source))
			if err != nil {
				t.Fatal(err)
			}
			command := regexp.MustCompile(`zip\s+(-[A-Za-z]+)\s+[^\n]*agent-overflow-darwin-arm64\.zip`).FindSubmatch(body)
			if len(command) != 2 {
				t.Fatal("Darwin zip invocation not found")
			}
			root := t.TempDir()
			bundle := "agent-overflow.app"
			versions := filepath.Join(root, bundle, "Contents", "Frameworks", "Example.framework", "Versions")
			if err := os.MkdirAll(filepath.Join(versions, "A"), 0o700); err != nil {
				t.Fatal(err)
			}
			mockexec.WriteFile(t, filepath.Join(versions, "A", "Example"), []byte("signed framework"), 0o700)
			if err := os.Symlink("A", filepath.Join(versions, "Current")); err != nil {
				t.Fatal(err)
			}
			archive := filepath.Join(t.TempDir(), "release.zip")
			cmd := exec.Command(zipTool, string(command[1]), archive, bundle)
			cmd.Dir = root
			if output, err := cmd.CombinedOutput(); err != nil {
				t.Fatalf("package: %v: %s", err, output)
			}
			reader, err := zip.OpenReader(archive)
			if err != nil {
				t.Fatal(err)
			}
			defer closeForTest(t, "the release archive", reader)
			for _, file := range reader.File {
				if file.Name != filepath.ToSlash(filepath.Join(bundle, "Contents", "Frameworks", "Example.framework", "Versions", "Current")) {
					continue
				}
				if file.Mode()&os.ModeSymlink == 0 {
					t.Fatal("framework link became a regular file")
				}
				content, err := file.Open()
				if err != nil {
					t.Fatal(err)
				}
				link, err := io.ReadAll(content)
				closeForTest(t, file.Name, content)
				if err != nil || string(link) != "A" {
					t.Fatalf("framework link changed: %q (%v)", link, err)
				}
				return
			}
			t.Fatal("framework link disappeared from release archive")
		})
	}
}

// The phone downloads its APK from the repository and asset name the release
// publishes; the Java constants are a second spelling of both, so pin them.
func TestAndroidApkUpdaterDownloadsThePublishedReleaseAsset(t *testing.T) {
	java, err := os.ReadFile(reporoot.Path(t, "mobile/android/app/src/main/java/dev/agentoverflow/app/update/ApkRelease.java"))
	if err != nil {
		t.Fatal(err)
	}
	constant := func(name string) string {
		match := regexp.MustCompile(`static final String ` + name + ` = "([^"]+)";`).FindSubmatch(java)
		if match == nil {
			t.Fatalf("ApkRelease.java has no %s constant", name)
		}
		return string(match[1])
	}
	if repository := constant("REPOSITORY"); repository != appupdate.ReleaseRepository {
		t.Errorf("ApkRelease.REPOSITORY = %q, want appupdate.ReleaseRepository %q", repository, appupdate.ReleaseRepository)
	}
	asset := constant("ASSET")
	workflow, err := os.ReadFile(reporoot.Path(t, ".github/workflows/release-build.yml"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(workflow), "dist/release/${{ env.VERSION }}/"+asset) {
		t.Errorf("the release workflow does not upload the APK as %q", asset)
	}
	candidate, err := os.ReadFile(reporoot.Path(t, "scripts/release-candidate.mjs"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(candidate), "'"+asset+"'") {
		t.Errorf("scripts/release-candidate.mjs does not publish %q", asset)
	}
}

// A successful build is not a shipped artifact: the headless backend was
// built locally but omitted from CI's upload list. Follow every raw upload
// through the package job, and compare against the build script's outputs.
func TestReleaseWorkflowCarriesEveryArtifactToPackaging(t *testing.T) {
	body, err := os.ReadFile(reporoot.Path(t, ".github/workflows/release-build.yml"))
	if err != nil {
		t.Fatal(err)
	}
	type step struct {
		If   string
		Uses string
		With map[string]string
	}
	var workflow struct {
		Jobs map[string]struct {
			Needs []string
			Steps []step
		}
	}
	if err := yaml.Unmarshal(body, &workflow); err != nil {
		t.Fatal(err)
	}
	packaging := workflow.Jobs["package"]
	consumed := map[string]bool{}
	for _, s := range packaging.Steps {
		if strings.HasPrefix(s.Uses, "actions/download-artifact@") {
			consumed[s.With["name"]] = true
		}
	}
	uploaded := map[string]bool{}
	for jobID, job := range workflow.Jobs {
		if jobID == "package" {
			continue
		}
		for _, s := range job.Steps {
			if !strings.HasPrefix(s.Uses, "actions/upload-artifact@") {
				continue
			}
			// A failure-only upload (traces of a failed gate) is never shipped.
			if strings.Contains(s.If, "failure()") {
				continue
			}
			if !consumed[s.With["name"]] {
				t.Errorf("%s upload %q is not downloaded for packaging", jobID, s.With["name"])
			}
			if !strings.Contains(" "+strings.Join(packaging.Needs, " ")+" ", " "+jobID+" ") {
				t.Errorf("packaging does not depend on %s", jobID)
			}
			for line := range strings.SplitSeq(s.With["path"], "\n") {
				uploaded[filepath.Base(strings.TrimSpace(line))] = true
			}
		}
	}
	script, err := os.ReadFile(reporoot.Path(t, "scripts/build-release.sh"))
	if err != nil {
		t.Fatal(err)
	}
	names := regexp.MustCompile(`\$OUT_DIR/([A-Za-z0-9._-]+)`).FindAllStringSubmatch(string(script), -1)
	if len(names) == 0 {
		t.Fatal("no build outputs found")
	}
	for _, name := range names {
		if !uploaded[name[1]] {
			t.Errorf("built artifact %s is absent from CI uploads", name[1])
		}
	}
	if !uploaded["agent-overflow-android.apk"] {
		t.Error("Android APK is absent from CI uploads")
	}
}

// A tag promotes tested bytes. It must never trigger platform builds or
// regenerate checksums over an unverified replacement payload.
func TestReleaseTagOnlyPromotesSavedCandidate(t *testing.T) {
	body, err := os.ReadFile(reporoot.Path(t, ".github/workflows/release-build.yml"))
	if err != nil {
		t.Fatal(err)
	}
	var workflow struct {
		Jobs map[string]struct {
			If          string
			Permissions map[string]string
			Steps       []struct {
				Name string
				Run  string
				Uses string
			}
		}
	}
	if err := yaml.Unmarshal(body, &workflow); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"linux-wsl", "macos", "android", "toolchain", "upgrade-check", "package"} {
		job := workflow.Jobs[name]
		if job.If != "github.event_name == 'workflow_dispatch'" {
			t.Errorf("%s must build only manual candidates", name)
		}
		if job.Permissions["contents"] == "write" {
			t.Errorf("candidate job %s must not publish", name)
		}
	}
	promote := workflow.Jobs["promote"]
	if promote.If != "github.event_name == 'push' && github.ref_type == 'tag'" {
		t.Fatal("promotion must run only for a pushed version tag")
	}
	verified := false
	published := false
	for _, step := range promote.Steps {
		if strings.Contains(step.Run, "scripts/release-candidate.mjs download") {
			verified = true
		}
		if strings.Contains(step.Run, "gh release create") {
			if !verified || !strings.Contains(step.Run, "--verify-tag") {
				t.Error("release must follow candidate verification and require an existing tag")
			}
			published = true
		}
		for _, forbidden := range []string{"build-release.sh", "package-release-assets.sh", "wails3", "build-apk.sh", "service-artifact-smoke", "release-service-smoke.sh"} {
			if strings.Contains(step.Run, forbidden) {
				t.Errorf("promotion must not rebuild/repackage: %s", forbidden)
			}
		}
	}
	if !verified || !published {
		t.Fatal("promotion must verify saved artifacts then publish them")
	}
	// Hosted runner SDK installations do not guarantee sdkmanager is on PATH.
	androidSDK := false
	for _, step := range workflow.Jobs["android"].Steps {
		if strings.HasPrefix(step.Uses, "android-actions/setup-android@") {
			androidSDK = true
		}
		if strings.Contains(step.Run, "build-apk.sh") && !androidSDK {
			t.Error("Android release must provision its SDK before building")
		}
	}
	if !androidSDK {
		t.Error("Android release must explicitly provision its SDK")
	}
}

// A Linux artifact's glibc requirement comes from the machine that builds
// it. validate_elf holds every artifact to GLIBC_FLOOR, and the job that
// builds them runs on a named runner image, so a moved "latest" label cannot
// change which distributions a release starts on.
func TestLinuxReleaseArtifactsHoldTheGlibcFloor(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the release scripts run on Unix")
	}
	artifact := filepath.Join(t.TempDir(), "agent-overflow")
	mockexec.WriteFile(t, artifact, append([]byte("\x7fELF"), make([]byte, 2<<20)...), 0o700)
	for _, tc := range []struct {
		name, symbols, wantErr string
	}{
		{"at the floor", "(GLIBC_2.2.5) malloc\n(GLIBC_2.34) pthread_create\n", ""},
		{"an older two-digit minor", "(GLIBC_2.4) __stack_chk_fail\n(GLIBC_2.17) clock_gettime\n", ""},
		{"above the floor", "(GLIBC_2.34) pthread_create\n(GLIBC_2.38) __isoc23_strtol\n", "requires glibc 2.38"},
		{"unreadable", "", "could not read the glibc versions"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tools := t.TempDir()
			stub := "#!/bin/sh\nprintf '%s' '" + tc.symbols + "'\n"
			mockexec.WriteFile(t, filepath.Join(tools, "objdump"), []byte(stub), 0o700)
			cmd := exec.Command("sh", "-c", `. scripts/release-common.sh; validate_elf "$1"`, "sh", artifact)
			cmd.Dir = reporoot.Dir(t)
			cmd.Env = append(os.Environ(), "PATH="+tools+string(os.PathListSeparator)+os.Getenv("PATH"))
			out, err := cmd.CombinedOutput()
			if tc.wantErr == "" {
				if err != nil {
					t.Fatalf("validate_elf refused it: %v\n%s", err, out)
				}
				return
			}
			if err == nil || !strings.Contains(string(out), tc.wantErr) {
				t.Fatalf("validate_elf err = %v, output %q, want %q", err, out, tc.wantErr)
			}
			if tc.name == "above the floor" && !strings.Contains(string(out), "__isoc23_strtol") {
				t.Errorf("the refusal does not name the symbol: %s", out)
			}
		})
	}

	body, err := os.ReadFile(reporoot.Path(t, ".github/workflows/release-build.yml"))
	if err != nil {
		t.Fatal(err)
	}
	var workflow struct {
		Jobs map[string]struct {
			RunsOn string `yaml:"runs-on"`
		}
	}
	if err := yaml.Unmarshal(body, &workflow); err != nil {
		t.Fatal(err)
	}
	job, ok := workflow.Jobs["linux-wsl"]
	if !ok {
		t.Fatal("the Linux and WSL build job is missing")
	}
	if job.RunsOn == "" || strings.HasSuffix(job.RunsOn, "-latest") {
		t.Errorf("the Linux and WSL build job runs on %q; it must name a runner image version", job.RunsOn)
	}
}

// Both Linux and macOS manual release candidates must run the supervised
// previous-release -> candidate artifact smoke before their artifacts ship,
// and tag promotion must never re-run it.
func TestReleaseWorkflowRunsServiceArtifactSmoke(t *testing.T) {
	body, err := os.ReadFile(reporoot.Path(t, ".github/workflows/release-build.yml"))
	if err != nil {
		t.Fatal(err)
	}
	var workflow struct {
		Jobs map[string]struct {
			Steps []struct {
				Name            string
				If              string
				ContinueOnError any `yaml:"continue-on-error"`
				Uses            string
				Run             string
			}
		}
	}
	if err := yaml.Unmarshal(body, &workflow); err != nil {
		t.Fatal(err)
	}
	for _, want := range []struct {
		job       string
		asset     string
		uploadUse string
	}{
		{"upgrade-check", "agent-overflow-headless-linux-amd64", "actions/upload-artifact@"},
		{"macos", "agent-overflow-darwin-arm64.zip", "actions/upload-artifact@"},
	} {
		job, ok := workflow.Jobs[want.job]
		if !ok {
			t.Fatalf("release workflow job %q is missing", want.job)
		}
		smokeIdx := -1
		uploadIdx := -1
		for i, step := range job.Steps {
			if strings.Contains(step.Run, "scripts/release-service-smoke.sh") &&
				strings.Contains(step.Run, want.asset) {
				smokeIdx = i
				if step.If != "" {
					t.Errorf("job %q smoke step must not carry an if condition (%q)", want.job, step.If)
				}
				if step.ContinueOnError == true || step.ContinueOnError == "true" {
					t.Errorf("job %q smoke step must not set continue-on-error", want.job)
				}
			}
			if strings.HasPrefix(step.Uses, want.uploadUse) && !strings.Contains(step.Name, "failure") {
				uploadIdx = i
			}
		}
		if smokeIdx < 0 {
			t.Errorf("job %q must run scripts/release-service-smoke.sh for %s", want.job, want.asset)
		} else if uploadIdx >= 0 && smokeIdx > uploadIdx {
			t.Errorf("job %q runs service artifact smoke after uploading its artifact", want.job)
		}
	}
	script, err := os.ReadFile(reporoot.Path(t, "scripts/release-service-smoke.sh"))
	if err != nil {
		t.Fatal(err)
	}
	for _, needle := range []string{"AO_SERVICE_SMOKE_BASELINE=", "AO_SERVICE_SMOKE_CANDIDATE=", "service-artifact-smoke"} {
		if !strings.Contains(string(script), needle) {
			t.Errorf("scripts/release-service-smoke.sh must invoke %s", needle)
		}
	}
}
