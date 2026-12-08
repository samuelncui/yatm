package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"testing"

	"github.com/stretchr/testify/require"
)

func installerShell(t *testing.T, script, input string, args ...string) (string, error) {
	t.Helper()
	// Execute the sourced installer against isolated test paths and process-local doubles.
	installer, err := filepath.Abs("../../install-release.sh")
	require.NoError(t, err)
	command := exec.Command("bash", append([]string{"-c", "source \"$1\"\nshift\n" + script, "installer-test", installer}, args...)...)
	// main creates the temporary directory before any step runs; a script may still set its own.
	command.Env = append(os.Environ(), "TMP_DIRECTORY="+t.TempDir())
	command.Stdin = strings.NewReader(input)
	output, err := command.CombinedOutput()
	return string(output), err
}

func TestInstallerVersionOrdering(t *testing.T) {
	output, err := installerShell(t, `
[[ "$(version_key v1.0.0-alpha.1)" < "$(version_key v1.0.0-alpha.2)" ]]
[[ "$(version_key v1.0.0-alpha.10)" < "$(version_key v1.0.0-beta.1)" ]]
[[ "$(version_key v1.0.0-rc.9)" < "$(version_key v1.0.0)" ]]
[[ "$(version_key v0.1.21)" < "$(version_key v1.0.0-alpha.1)" ]]
! version_key '../unsafe'
parse_options --version 1.0.0-alpha.1
[[ "$RELEASE_VERSION" == v1.0.0-alpha.1 ]]
parse_options --version v1.0.0-alpha.1
[[ "$RELEASE_VERSION" == v1.0.0-alpha.1 ]]
`, "")
	require.NoError(t, err, output)
}

func TestInstallerPrereleasePatchVersions(t *testing.T) {
	for _, test := range []struct {
		current, target, wantError string
	}{
		{"", "v1.0.0-alpha.2.1", ""},
		{"v0.1.21", "v1.0.0-alpha.2.1", ""},
		{"v1.0.0-alpha.2", "v1.0.0-alpha.2.1", ""},
		{"v1.0.0-alpha.2.1", "v1.0.0-alpha.2.1", ""},
		{"v1.0.0-alpha.2.1", "v1.0.0-alpha.2.10", ""},
		{"v1.0.0-alpha.2.10", "v1.0.0-alpha.3", ""},
		{"v1.0.0-alpha.2.1", "v1.0.0-beta.1", ""},
		{"v1.0.0-beta.1.1", "v1.0.0-rc.1", ""},
		{"v1.0.0-rc.1.1", "v1.0.0", ""},
		{"v1.0.0-alpha.2.1", "v1.0.0-alpha.2", "Refusing downgrade"},
		{"v1.0.0-alpha.2.10", "v1.0.0-alpha.2.2", "Refusing downgrade"},
		{"v1.0.0", "v1.0.0-alpha.2.1", "Refusing downgrade"},
		{"", "v1.0.0-alpha.2.", "Unsupported version"},
		{"", "v1.0.0-alpha.2..1", "Unsupported version"},
		{"", "v1.0.0-alpha.2.x", "Unsupported version"},
	} {
		t.Run(test.current+"-to-"+test.target, func(t *testing.T) {
			// Keep version admission independent of downloads and service mutations.
			root := t.TempDir()
			if test.current != "" {
				require.NoError(t, os.WriteFile(filepath.Join(root, "VERSION"), []byte(test.current), 0o600))
			}

			// Exercise the actual upgrade decision, including numeric patch ordering.
			output, err := installerShell(t, `
INSTALL_DIRECTORY="$1"
RELEASE_VERSION="$2"
resolve_version
`, "", root, test.target)
			if test.wantError != "" {
				require.Error(t, err, output)
				require.Contains(t, output, test.wantError)
				return
			}
			require.NoError(t, err, output)
		})
	}
}

func TestInstallerOptionValues(t *testing.T) {
	for _, option := range []string{"--version", "--archive", "--checksum", "--install-dir", "--service", "--config"} {
		for _, extra := range []string{"", "--check"} {
			output, err := installerShell(t, `parse_options "$1" "$2"`, "", option, extra)
			require.Error(t, err, output)
			require.Contains(t, output, "Missing value for "+option)
		}
	}

	// Help still consumes and validates all supplied options before printing usage.
	output, err := installerShell(t, `parse_options --help --unexpected`, "")
	require.Error(t, err, output)
	require.Contains(t, output, "Unknown option: --unexpected")

	output, err = installerShell(t, `usage`, "")
	require.NoError(t, err, output)
	for _, tool := range []string{"curl", "jq", "tar", "sha256sum", "systemctl", "cp", "du", "df", "readlink", "mktemp", "find", "flock", "tee", "awk", "grep", "sed", "mv", "rm", "mkdir", "chmod", "date", "sleep", "id", "uname", "cat"} {
		require.Contains(t, output, tool)
	}
}

func TestInstallerFailureBoundaries(t *testing.T) {
	for _, test := range []struct {
		name, failure, input string
		wantSuccess          bool
		want, absent         []string
	}{
		{
			name: "success", input: "y\n", wantSuccess: true,
			want: []string{
				"phase:quiesce", "service:stop", "backup", "phase:prepare",
				"phase:commit\nverify-backup\nextract-backup\nphase:cleanup\nphase:config-apply\nreplacement-allowed",
			},
			absent: []string{"phase:validate", "phase:abort", "service:start"},
		},
		{name: "prepare failure", failure: "prepare", want: []string{"phase:abort", "service:start", "Stage: reversed"}, absent: []string{"phase:commit", "replacement-allowed"}},
		{name: "report declined", input: "n\n", wantSuccess: true, want: []string{"phase:abort", "service:start"}, absent: []string{"phase:commit", "replacement-allowed"}},
		{name: "report EOF", wantSuccess: true, want: []string{"phase:abort", "service:start"}, absent: []string{"phase:commit", "replacement-allowed"}},
		{name: "commit failure", failure: "commit", input: "y\n", want: []string{"phase:commit", "Stage: commit", "service:stop"}, absent: []string{"phase:abort", "service:start", "replacement-allowed"}},
		{
			name: "backup checksum failure", failure: "checksum", input: "y\n",
			want:   []string{"verify-backup", "Stage: commit"},
			absent: []string{"extract-backup", "phase:cleanup", "phase:config-apply", "replacement-allowed", "service:start"},
		},
		{
			name: "backup extraction failure", failure: "extract", input: "y\n",
			want:   []string{"extract-backup", "Stage: commit"},
			absent: []string{"phase:cleanup", "phase:config-apply", "replacement-allowed", "service:start"},
		},
		{
			name: "cleanup failure", failure: "cleanup", input: "y\n",
			want:   []string{"phase:cleanup", "Stage: cleanup", "service:stop"},
			absent: []string{"phase:validate", "phase:abort", "phase:config-apply", "replacement-allowed", "service:start"},
		},
		{name: "backup failure", failure: "backup", want: []string{"Stage: backup"}, absent: []string{"phase:prepare", "replacement-allowed"}},
		{name: "abort failure", failure: "abort", input: "n\n", want: []string{"Abort failed", "phase:abort"}, absent: []string{"service:start", "replacement-allowed"}},
		{name: "busy", failure: "quiesce", want: []string{"phase:quiesce"}, absent: []string{"service:stop", "\nbackup\n", "phase:prepare"}},
	} {
		t.Run(test.name, func(t *testing.T) {
			// Inject failures at the service/backup/migration boundary, not inside the domain conversion.
			output, err := installerShell(t, `
SCHEMA=legacy
SERVICE_ACTIVE=1
FAIL_PHASE="$1"
WORK_DIRECTORY="$2"
BACKUP_DIRECTORY="$2"
INSTALL_DIRECTORY="$2/install"
REPORT_DIRECTORY="$2"
CONFIG_CHANGED=true
run_migrator() {
  echo "phase:$2"
  if [[ "$2" == cleanup ]]; then
    [[ "$*" == "-phase cleanup -backup-root $WORK_DIRECTORY/backup -install-root $INSTALL_DIRECTORY --confirm" ]] || return 1
  fi
  [[ "$2" != "$FAIL_PHASE" ]]
}
systemctl() { echo "service:$1"; }
quiesce_and_stop() { run_migrator -phase quiesce --confirm; STAGE=stopping; systemctl stop "$SERVICE_NAME"; }
backup_installation() { STAGE=backup; echo backup; [[ "$FAIL_PHASE" != backup ]]; }
sha256sum() { echo verify-backup; [[ "$FAIL_PHASE" != checksum ]]; }
tar() { echo extract-backup; [[ "$FAIL_PHASE" != extract ]]; }
trap 'on_failure "$?"' ERR
upgrade_existing
echo replacement-allowed
`, test.input, test.failure, t.TempDir())

			// No failed or declined migration may reach replacement or restart an uncertain catalog.
			if test.wantSuccess {
				require.NoError(t, err, output)
			} else {
				require.Error(t, err, output)
			}
			require.LessOrEqual(t, strings.Count(output, "phase:cleanup"), 1, output)
			for _, want := range test.want {
				require.Contains(t, output, want)
			}
			for _, absent := range test.absent {
				require.NotContains(t, output, absent)
			}
		})
	}
}

func TestInstallerPreservesUserOwnedFiles(t *testing.T) {
	// Include obsolete release resources and customized files with their original modes.
	root := t.TempDir()
	installed := filepath.Join(root, "installed")
	candidate := filepath.Join(root, "candidate")
	for _, file := range []string{"config.yaml", "config.example.yaml", "scripts/mount", "helper", "yatm-httpd.service", "local-note", "yatm-httpd", "frontend/obsolete.js", "docs/obsolete.md"} {
		path := filepath.Join(installed, file)
		require.NoError(t, os.MkdirAll(filepath.Dir(path), 0700))
		require.NoError(t, os.WriteFile(path, []byte("existing "+file), 0600))
	}
	for _, file := range []string{
		"templates/config.example.yaml", "templates/scripts/mount", "templates/yatm-httpd.service",
		"yatm-httpd", "yatm-cli", "yatm-export-library", "yatm-lto-info", "yatm-migrate", "install-release.sh",
		"VERSION", "COMMIT", "README.md", "CONTEXT.md", "LICENSE", "licenses/example.txt",
		"skills/yatm/SKILL.md", "frontend/index.html", "docs/new.md",
	} {
		path := filepath.Join(candidate, file)
		require.NoError(t, os.MkdirAll(filepath.Dir(path), 0700))
		require.NoError(t, os.WriteFile(path, []byte("candidate "+file), 0600))
	}

	// Replace only release-owned resources; upgrades cannot opt into script or unit replacement.
	output, err := installerShell(t, `
INSTALL_DIRECTORY="$1"
RELEASE_DIRECTORY="$2"
CURRENT_VERSION=v0.1.21
BACKUP_COMPLETE=1
install_managed_files
`, "", installed, candidate)
	require.NoError(t, err, output)
	for _, file := range []string{"config.yaml", "scripts/mount", "helper", "yatm-httpd.service", "local-note"} {
		data, err := os.ReadFile(filepath.Join(installed, file))
		require.NoError(t, err)
		require.Equal(t, "existing "+file, string(data))
		info, err := os.Stat(filepath.Join(installed, file))
		require.NoError(t, err)
		require.Equal(t, os.FileMode(0600), info.Mode().Perm())
	}
	data, err := os.ReadFile(filepath.Join(installed, "yatm-httpd"))
	require.NoError(t, err)
	require.Equal(t, "candidate yatm-httpd", string(data))
	require.NoFileExists(t, filepath.Join(installed, "frontend/obsolete.js"))
	require.NoFileExists(t, filepath.Join(installed, "docs/obsolete.md"))
	require.NoFileExists(t, filepath.Join(installed, "config.example.yaml"))
}

func TestInstallerCancellationDoesNotInterrupt(t *testing.T) {
	for _, input := range []string{"n\n", ""} {
		// A verified candidate carries the only explanation presented before consent.
		root := t.TempDir()
		output, err := installerShell(t, `
INSTALL_DIRECTORY="$1/yatm"
identify_platform() { :; }
flock() { :; }
resolve_version() { CURRENT_VERSION=v0.1.21; RELEASE_VERSION=v1.0.0-alpha.1; }
download_release() { mkdir -p "$RELEASE_DIRECTORY/docs/operations"; printf 'Candidate migration guide\n' > "$RELEASE_DIRECTORY/docs/operations/migration.md"; }
inspect_installation() { :; }
plan_configuration() { CONFIG_CHANGED=false; }
systemctl() { echo unexpected-service-operation; return 1; }
run_migrator() { echo unexpected-migration-operation; return 1; }
main
`, input, root)

		// Both explicit cancellation and EOF preserve the report and avoid service changes.
		require.NoError(t, err, output)
		require.Contains(t, output, "Candidate migration guide")
		require.Contains(t, output, "Installation cancelled")
		require.NotContains(t, output, "unexpected-")
		reports, err := filepath.Glob(filepath.Join(root, "yatm/.backup/*/upgrade.log"))
		require.NoError(t, err)
		require.Len(t, reports, 1)
		data, err := os.ReadFile(reports[0])
		require.NoError(t, err)
		require.Contains(t, string(data), "Installation cancelled")
	}
}

func TestInstallerReadOnlyCheckDoesNotInterrupt(t *testing.T) {
	// Read-only checking keeps its candidate outside the installation and never creates retention data.
	root := t.TempDir()
	output, err := installerShell(t, `
INSTALL_DIRECTORY="$1/yatm"
identify_platform() { :; }
resolve_version() { CURRENT_VERSION=v0.1.21; RELEASE_VERSION=v1.0.0-alpha.1; }
download_release() { mkdir -p "$RELEASE_DIRECTORY/docs/operations"; printf 'Candidate guide\n' > "$RELEASE_DIRECTORY/docs/operations/migration.md"; printf 'abc123\n' > "$RELEASE_DIRECTORY/COMMIT"; }
inspect_installation() { echo read-only-inspection; }
plan_configuration() { :; }
systemctl() { echo unexpected-service-operation; return 1; }
main --check
`, "", root)
	require.NoError(t, err, output)
	require.Contains(t, output, "Read-only installation checks passed")
	// The extracted package is removed on exit, so the check names durable copies of the guide.
	require.Contains(t, output, "docs/operations/migration.md in the release package, or https://github.com/samuelncui/yatm/blob/abc123/docs/operations/migration.md")
	require.NotContains(t, output, "Migration guide from the verified release")
	require.NotContains(t, output, "Candidate guide\n")
	require.NotContains(t, output, "unexpected-")
	require.NoDirExists(t, filepath.Join(root, "yatm"))
}

func TestInstallerReportsScriptsDifferingFromTemplates(t *testing.T) {
	// Preserved scripts are compared with the candidate templates of their kind; matching ones stay silent.
	root := t.TempDir()
	templates := filepath.Join(root, "release/templates/scripts")
	scripts := filepath.Join(root, "yatm/scripts")
	for _, kind := range []string{"tape", "disc", "volume"} {
		require.NoError(t, os.MkdirAll(filepath.Join(templates, kind), 0700))
	}
	require.NoError(t, os.MkdirAll(scripts, 0700))
	for name, content := range map[string]string{
		"tape/encrypt": "encrypt\n", "tape/mount.openltfs": "mount new\n", "tape/get_device": "sysfs\n", "tape/mount": "bare\n",
		"tape/info": "lto-info --json\n", "tape/format": "mkltfs\n", "disc/info": "blkid\n", "disc/mount": "disc mount\n",
		"volume/format": "ext4\n", "volume/format.btrfs-zoned": "btrfs\n", "volume/mount": "volume mount\n",
	} {
		require.NoError(t, os.WriteFile(filepath.Join(templates, name), []byte(content), 0700))
	}
	for name, content := range map[string]string{
		"encrypt": "encrypt\n", "mount.openltfs.local": "mount old\n", "custom": "custom\n", "get_device": "sg_map\n", "mount": "bare\n",
		"readinfo": "lto-info --barcode\n", "mkfs": "mkltfs\n", "disc_info": "blkid\n", "volume_format.btrfs-zoned": "btrfs old\n",
	} {
		require.NoError(t, os.WriteFile(filepath.Join(scripts, name), []byte(content), 0700))
	}
	require.NoError(t, os.WriteFile(filepath.Join(root, "preflight.json"), []byte(`{"scripts":[
{"kind":"tape","role":"encrypt","path":"./scripts/encrypt"},{"kind":"tape","role":"mount","path":"./scripts/mount.openltfs.local"},
{"kind":"tape","role":"umount","path":"./scripts/custom"},{"kind":"tape","role":"info","path":"./scripts/readinfo"},
{"kind":"tape","role":"format","path":"./scripts/mkfs"},{"kind":"disc","role":"info","path":"./scripts/disc_info"},
{"kind":"volume","role":"format","path":"./scripts/volume_format.btrfs-zoned"}]}`), 0600))
	output, err := installerShell(t, `
TMP_DIRECTORY="$1"
INSTALL_DIRECTORY="$1/yatm"
RELEASE_DIRECTORY="$1/release"
CURRENT_VERSION=v1.0.0-alpha.2
report_script_templates
`, "", root)
	require.NoError(t, err, output)
	// A local copy compares with the template it is named after, and a kind_ prefix names the kind's template.
	require.Contains(t, output, "Manual check: configured script ./scripts/mount.openltfs.local differs from bundled template templates/scripts/tape/mount.openltfs:")
	require.Contains(t, output, "-mount new\n+mount old\n")
	require.Contains(t, output, "Manual check: configured script ./scripts/volume_format.btrfs-zoned differs from bundled template templates/scripts/volume/format.btrfs-zoned:")
	// A name without a template, such as v0.1.x readinfo, compares with the template of its role.
	require.Contains(t, output, "Manual check: configured script ./scripts/readinfo differs from bundled template templates/scripts/tape/info:")
	require.Contains(t, output, "-lto-info --json\n+lto-info --barcode\n")
	require.Contains(t, output, "Manual check: configured script ./scripts/custom differs from bundled template templates/scripts/tape/umount:")
	// Helpers beside the scripts compare with their kind's template of the same name, once.
	require.Contains(t, output, "Manual check: unconfigured file scripts/get_device differs from bundled template templates/scripts/tape/get_device;")
	require.Equal(t, 1, strings.Count(output, "unconfigured file"), output)
	for _, silent := range []string{"scripts/encrypt", "scripts/mkfs", "scripts/disc_info", "file scripts/mount "} {
		require.NotContains(t, output, silent)
	}

	// A fresh installation copies the templates and has nothing to compare.
	output, err = installerShell(t, `
TMP_DIRECTORY="$1"
INSTALL_DIRECTORY="$1/yatm"
RELEASE_DIRECTORY="$1/release"
CURRENT_VERSION=none
report_script_templates
`, "", root)
	require.NoError(t, err, output)
	require.Empty(t, output)
}

func TestInstallerFreshCheckUsesFinalDirectory(t *testing.T) {
	// Stage the supplied configuration separately without changing the final installation path.
	root := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(root, "release/templates/scripts"), 0700))
	require.NoError(t, os.WriteFile(filepath.Join(root, "provided.yaml"), []byte("database: {}\n"), 0600))
	output, err := installerShell(t, `
TMP_DIRECTORY="$1"
INSTALL_DIRECTORY="$1/installed"
RELEASE_DIRECTORY="$1/release"
FRESH_CONFIG="$1/provided.yaml"
CURRENT_VERSION=none
CHECK_ONLY=1
run_migrator() {
  [[ "$*" == *"-install-root $INSTALL_DIRECTORY"* && "$*" == *-fresh-install* ]]
  printf '%s\n' '{"schema":"empty","server_url":"http://127.0.0.1:8080","warnings":[]}'
}
verify_service_ownership() { :; }
inspect_installation
`, "", root)

	// Absolute config paths are interpreted by fresh inspection, not by the staging directory.
	require.NoError(t, err, output)
	require.NoDirExists(t, filepath.Join(root, "installed"))
}

func TestInstallerLogOpensWithInspectionReview(t *testing.T) {
	// The inspection runs before the attempt's log exists; its review lines are shown once and open that log.
	root := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(root, "release/templates/scripts"), 0700))
	require.NoError(t, os.WriteFile(filepath.Join(root, "provided.yaml"), []byte("database: {}\n"), 0600))
	output, err := installerShell(t, `
TMP_DIRECTORY="$1"
INSTALL_DIRECTORY="$1/installed"
RELEASE_DIRECTORY="$1/release"
FRESH_CONFIG="$1/provided.yaml"
CURRENT_VERSION=none
flock() { :; }
run_migrator() { printf '%s\n' '{"schema":"empty","server_url":"http://127.0.0.1:8080","warnings":["replace the example script"]}'; }
verify_service_ownership() { :; }
inspect_installation
begin_attempt
echo attempt-started
`, "", root)
	require.NoError(t, err, output)
	require.Equal(t, 1, strings.Count(output, "Manual check: replace the example script"), output)

	reports, err := filepath.Glob(filepath.Join(root, "installed/.backup/*/upgrade.log"))
	require.NoError(t, err)
	require.Len(t, reports, 1)
	data, err := os.ReadFile(reports[0])
	require.NoError(t, err)
	require.True(t, strings.HasPrefix(string(data), "Passed: configuration"), string(data))
	review, attempt := strings.Index(string(data), "Manual check: replace the example script"), strings.Index(string(data), "attempt-started")
	require.GreaterOrEqual(t, review, 0, string(data))
	require.Greater(t, attempt, review, string(data))
}

func TestInstallerLogOpensWithLegacyChecksumNotice(t *testing.T) {
	// A legacy candidate skips the inspection; its missing-checksum notice is shown once and opens the log.
	root := t.TempDir()
	output, err := installerShell(t, `
TMP_DIRECTORY="$1"
INSTALL_DIRECTORY="$1/installed"
RELEASE_DIRECTORY="$1/release"
RELEASE_VERSION=v0.1.21
LEGACY=1
mkdir -p "$INSTALL_DIRECTORY"
flock() { :; }
fetch() {
  local stage="$TMP_DIRECTORY/stage" program
  mkdir -p "$stage/frontend"
  printf 'v0.1.21\n' > "$stage/VERSION"
  : > "$stage/frontend/index.html"
  for program in yatm-httpd yatm-export-library yatm-lto-info; do : > "$stage/$program"; chmod +x "$stage/$program"; done
  tar -czf "$3" -C "$stage" .
}
download_release
begin_attempt
echo attempt-started
`, "", root)
	require.NoError(t, err, output)
	require.Equal(t, 1, strings.Count(output, "Manual check: legacy release v0.1.21 has no publisher checksum"), output)

	reports, err := filepath.Glob(filepath.Join(root, "installed/.backup/*/upgrade.log"))
	require.NoError(t, err)
	require.Len(t, reports, 1)
	data, err := os.ReadFile(reports[0])
	require.NoError(t, err)
	require.True(t, strings.HasPrefix(string(data), "Manual check: legacy release v0.1.21 has no publisher checksum"), string(data))
}

func TestInstallerPostReplacementFailureKeepsServiceStopped(t *testing.T) {
	for _, stage := range []string{"commit", "cleanup", "replace-programs", "readiness"} {
		// An uncertain catalog or mixed program tree must stay offline until complete-backup recovery.
		output, err := installerShell(t, `
STAGE="$1"
INSTALLATION_CHANGED=1
systemctl() { echo "service:$1"; }
on_failure 1
`, "", stage)
		require.Error(t, err)
		require.Contains(t, output, "service:stop")
		require.NotContains(t, output, "service:start")
	}
}

func TestInstallerReadinessRequiresTargetProcess(t *testing.T) {
	for _, test := range []struct {
		name, pid, response string
		changePID, inactive bool
		wantSuccess         bool
	}{
		{name: "matching process", pid: "101", response: `{"process_id":101}`, wantSuccess: true},
		{name: "foreign ready endpoint", pid: "101", response: `{"process_id":202}`},
		{name: "missing process identity", pid: "101", response: `{}`},
		{name: "no running process", pid: "0", response: `{"process_id":0}`},
		{name: "inactive service", pid: "101", response: `{"process_id":101}`, inactive: true},
		{name: "restart during checks", pid: "101", response: `{"process_id":101}`, changePID: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			// Keep the endpoint ready while independently controlling the target service identity.
			root := t.TempDir()
			for name, body := range map[string]string{
				"pid":          test.pid,
				"status.json":  test.response,
				"curl":         "#!/bin/sh\ncat \"$TEST_STATUS\"\n",
				"yatm-cli":     "#!/bin/sh\nprintf 'checked-cli:%s\\n' \"$*\"\n",
				"yatm-migrate": "#!/bin/sh\nif [ \"$CHANGE_PID\" = true ]; then printf '202' > \"$TEST_PID\"; fi\nprintf 'checked-frontend\\n'\n",
			} {
				require.NoError(t, os.WriteFile(filepath.Join(root, name), []byte(body), 0700))
			}
			changePID, inactive := "false", "false"
			if test.changePID {
				changePID = "true"
			}
			if test.inactive {
				inactive = "true"
			}
			output, err := installerShell(t, `
INSTALL_DIRECTORY="$1"
TMP_DIRECTORY="$1"
SERVER_URL=http://127.0.0.1:18671
SERVICE_NAME=target.service
STAGE=readiness
export PATH="$1:$PATH" TEST_PID="$1/pid" TEST_STATUS="$1/status.json" CHANGE_PID="$2"
INACTIVE="$3"
systemctl() {
  case "$1" in
    show) cat "$TEST_PID" ;;
    is-active) [[ "$INACTIVE" == false ]] ;;
    stop) echo "stopped:$2" ;;
    *) return 1 ;;
  esac
}
sleep() { :; }
trap 'on_failure "$?"' ERR
check_readiness
echo accepted
`, "", root, changePID, inactive)

			// A foreign endpoint or restart cannot make an unrelated service pass activation.
			if test.wantSuccess {
				require.NoError(t, err, output)
				require.Contains(t, output, "accepted")
				for file, operation := range map[string]string{"library.json": "ls", "jobs.json": "job list --limit 1"} {
					data, err := os.ReadFile(filepath.Join(root, file))
					require.NoError(t, err)
					require.Equal(t, "checked-cli:--server http://127.0.0.1:18671 --timeout 3s "+operation+"\n", string(data))
				}
				require.NotContains(t, output, "stopped:")
				return
			}
			require.Error(t, err, output)
			require.NotContains(t, output, "accepted")
			require.NotContains(t, output, "stopped:target.service")
			if test.changePID {
				require.Contains(t, output, "checked-frontend")
				require.Contains(t, output, "changed or stopped")
				return
			}
			require.NotContains(t, output, "checked-cli")
			require.Contains(t, output, "does not belong")
		})
	}
}

func TestInstallerMissingGuidePreventsStop(t *testing.T) {
	// Reject incomplete major-upgrade candidates after inspection but before consent or service mutation.
	output, err := installerShell(t, `
INSTALL_DIRECTORY="$1/yatm"
identify_platform() { :; }
flock() { :; }
resolve_version() { CURRENT_VERSION=v0.1.8; RELEASE_VERSION=v1.0.0-alpha.1; }
download_release() { mkdir "$RELEASE_DIRECTORY"; }
inspect_installation() { :; }
systemctl() { echo unexpected-service-operation; return 1; }
main
`, "y\n", t.TempDir())
	require.Error(t, err, output)
	require.Contains(t, output, "missing its migration guide")
	require.NotContains(t, output, "unexpected-")
}

func TestInstallerSameVersionStillOffersSkill(t *testing.T) {
	// Installed programs agree on the release identity; a rerun is not a replacement operation.
	root := t.TempDir()
	for _, program := range []string{"yatm-httpd", "yatm-cli", "yatm-migrate", "yatm-export-library", "yatm-lto-info"} {
		body := "#!/bin/sh\nprintf '%s\\n' '{\"program\":\"" + program +
			"\",\"version\":\"v1.0.0-alpha.1\",\"commit\":\"candidate\"}'\n"
		require.NoError(t, os.WriteFile(filepath.Join(root, program), []byte(body), 0700))
	}
	require.NoError(t, os.WriteFile(filepath.Join(root, "COMMIT"), []byte("candidate"), 0600))
	require.NoError(t, os.WriteFile(filepath.Join(root, "VERSION"), []byte("v1.0.0-alpha.1"), 0600))
	output, err := installerShell(t, `
INSTALL_DIRECTORY="$1"
identify_platform() { :; }
flock() { :; }
resolve_version() { CURRENT_VERSION=v1.0.0-alpha.1; RELEASE_VERSION=v1.0.0-alpha.1; }
download_release() { mkdir -p "$RELEASE_DIRECTORY"; printf candidate > "$RELEASE_DIRECTORY/COMMIT"; }
inspect_installation() { :; }
plan_configuration() { CONFIG_CHANGED=false; }
offer_skill() { echo offer-skill; }
managed_install_matches_candidate() { :; }
check_readiness() { echo checked-readiness; }
backup_installation() { echo unexpected-backup; return 1; }
systemctl() { [[ "$1" == start ]] && { echo service:start; return; }; echo unexpected-service-operation; return 1; }
main
`, "", root)

	// The rerun preserves all active files while keeping the optional installation entry point.
	require.NoError(t, err, output)
	require.Contains(t, output, "already installed")
	require.Contains(t, output, "offer-skill")
	require.Contains(t, output, "service:start")
	require.Contains(t, output, "checked-readiness")
	require.NotContains(t, output, "unexpected-")
}

func TestInstallerSkillWithoutNodeIsOptional(t *testing.T) {
	// Restrict the test user's dependency lookup without modifying the host tool installation.
	root := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(root, "skills/yatm"), 0700))
	require.NoError(t, os.WriteFile(filepath.Join(root, "skills/yatm/SKILL.md"), []byte("fixture"), 0600))
	require.NoError(t, os.Mkdir(filepath.Join(root, "bin"), 0700))
	require.NoError(t, os.Symlink("/bin/sh", filepath.Join(root, "bin/sh")))
	output, err := installerShell(t, `
INSTALL_DIRECTORY="$1"
SUDO_USER=skill-fixture
id() { if [[ "$1" == -un ]]; then echo skill-fixture; fi; }
export PATH="$1/bin"
offer_skill
echo installation-unaffected
`, "", root)

	// Missing optional dependencies are reported without installing tools or failing YATM.
	require.NoError(t, err, output)
	require.Contains(t, output, "Node/npm are not available")
	require.Contains(t, output, "They were not installed")
	require.Contains(t, output, "installation-unaffected")
}

func TestInstallerRejectsUnknownInstalledVersion(t *testing.T) {
	// Version detection never interprets an unrecognized existing installation as a fresh install.
	root := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(root, "VERSION"), []byte("development"), 0600))
	output, err := installerShell(t, `
INSTALL_DIRECTORY="$1"
RELEASE_VERSION=v1.0.0-alpha.1
resolve_version
`, "", root)
	require.Error(t, err, output)
	require.Contains(t, output, "Installed VERSION is unrecognized")
}

func TestInstallerRejectsChecksumBeforeCandidateExecution(t *testing.T) {
	// A bad checksum fails before any candidate is extracted or executed.
	root := t.TempDir()
	archive := filepath.Join(root, "candidate.tar.gz")
	checksum := filepath.Join(root, "candidate.sha256")
	require.NoError(t, os.WriteFile(archive, []byte("invalid candidate"), 0600))
	require.NoError(t, os.WriteFile(checksum, []byte(strings.Repeat("0", 64)), 0600))
	output, err := installerShell(t, `
TMP_DIRECTORY="$1"
RELEASE_DIRECTORY="$1/release"
RELEASE_VERSION=v1.0.0-alpha.1
LOCAL_ARCHIVE="$2"
CHECKSUM_FILE="$3"
download_release
`, "", root, archive, checksum)
	require.Error(t, err, output)
	require.Contains(t, output, "Release checksum mismatch")
	require.NoDirExists(t, filepath.Join(root, "release"))
}

func TestInstallerRejectsReservedDirectoryConflict(t *testing.T) {
	// A non-directory at the archive retention path is never adopted or overwritten.
	root := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(root, ".backup"), []byte("keep"), 0600))
	output, err := installerShell(t, `
INSTALL_DIRECTORY="$1"
flock() { :; }
begin_attempt
`, "", root)
	require.Error(t, err, output)
	require.Contains(t, output, "Reserved .backup path is not a directory")
	data, readErr := os.ReadFile(filepath.Join(root, ".backup"))
	require.NoError(t, readErr)
	require.Equal(t, "keep", string(data))
}

func TestInstallerBackupMismatchStopsBeforeMigration(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("The supported installer verifies backups with Linux GNU tar")
	}

	// Deliberately corrupt the snapshot after a successful copy to exercise actual verification.
	root := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(root, "VERSION"), []byte("v0.1.8"), 0600))
	output, err := installerShell(t, `
INSTALL_DIRECTORY="$1"
CURRENT_VERSION=v0.1.8
SCHEMA=legacy
begin_attempt
systemctl() { :; }
run_migrator() { [[ "$2" == quiesce || "$2" == config-check ]]; }
tar() { [[ "$*" != *-dzf* ]] || return 1; command tar "$@"; }
trap 'on_failure "$?"' ERR
upgrade_existing
echo unexpected-migration-complete
`, "y\n", root)
	require.Error(t, err, output)
	require.Contains(t, output, "Stage: backup")
	require.NotContains(t, output, "unexpected-migration-complete")
}

func TestInstallerRejectsAmbiguousFreshRoot(t *testing.T) {
	for _, name := range []string{"ordinary file", "symlink", "hidden directory"} {
		t.Run(name, func(t *testing.T) {
			root := t.TempDir()
			switch name {
			case "ordinary file":
				require.NoError(t, os.WriteFile(filepath.Join(root, "note"), []byte("keep"), 0o600))
			case "symlink":
				require.NoError(t, os.Symlink(t.TempDir(), filepath.Join(root, "content")))
			case "hidden directory":
				require.NoError(t, os.Mkdir(filepath.Join(root, ".hidden"), 0o700))
			}
			output, err := installerShell(t, `INSTALL_DIRECTORY="$1"; reject_ambiguous_fresh_root`, "", root)
			require.Error(t, err, output)
			require.Contains(t, output, "non-empty installation directory")
		})
	}
}

func TestInstallerFreshRetryAcceptsOnlyRetainedBackups(t *testing.T) {
	root := t.TempDir()
	require.NoError(t, os.Mkdir(filepath.Join(root, ".backup"), 0o700))

	// A cancelled fresh installation leaves its report, but no active installation content to classify.
	output, err := installerShell(t, `INSTALL_DIRECTORY="$1"; reject_ambiguous_fresh_root`, "", root)
	require.NoError(t, err, output)
	require.NoError(t, os.WriteFile(filepath.Join(root, "note"), []byte("user data"), 0o600))
	_, err = installerShell(t, `INSTALL_DIRECTORY="$1"; reject_ambiguous_fresh_root`, "", root)
	require.Error(t, err)
}

func TestInstallerBindsServiceOwnershipBeforeInspection(t *testing.T) {
	root := t.TempDir()
	unit := filepath.Join(root, "yatm-httpd.service")
	require.NoError(t, os.WriteFile(unit, []byte("unit"), 0o600))
	for _, test := range []struct {
		name, current, load, fragment, work string
		wantSuccess                         bool
	}{
		{name: "fresh unused name", current: "none", load: "not-found", wantSuccess: true},
		{name: "fresh foreign unit", current: "none", load: "loaded", fragment: "/other/yatm.service", work: "/other"},
		{name: "owned installed unit", current: "v1.0.0-alpha.1", load: "loaded", fragment: unit, work: root, wantSuccess: true},
		{name: "installed foreign unit", current: "v1.0.0-alpha.1", load: "loaded", fragment: "/other/yatm.service", work: root},
	} {
		t.Run(test.name, func(t *testing.T) {
			output, err := installerShell(t, `
INSTALL_DIRECTORY="$1"; CURRENT_VERSION="$2"; LOAD="$3"; FRAGMENT="$4"; WORK="$5"
service_property() { case "$1" in LoadState) printf '%s\n' "$LOAD";; FragmentPath) printf '%s\n' "$FRAGMENT";; WorkingDirectory) printf '%s\n' "$WORK";; esac; }
readlink() { printf '%s\n' "${2:-$1}"; }
verify_service_ownership
`, "", root, test.current, test.load, test.fragment, test.work)
			if test.wantSuccess {
				require.NoError(t, err, output)
			} else {
				require.Error(t, err, output)
			}
		})
	}
}

func TestInstallerFreshServiceConflictPrecedesInstallationWrite(t *testing.T) {
	root := filepath.Join(t.TempDir(), "yatm")
	output, err := installerShell(t, `
INSTALL_DIRECTORY="$1"
identify_platform() { :; }
resolve_version() { CURRENT_VERSION=none; RELEASE_VERSION=v1.0.0-alpha.2; }
service_property() { case "$1" in LoadState) echo loaded;; FragmentPath) echo /other/yatm.service;; WorkingDirectory) echo /other;; esac; }
download_release() { echo unexpected-download; return 1; }
main
`, "", root)
	require.Error(t, err, output)
	require.Contains(t, output, "not owned by this fresh installation")
	require.NotContains(t, output, "unexpected-download")
	require.NoDirExists(t, root)
}

func TestInstallerRestoresAdmissionWhenQuiesceOrStopIsUncertain(t *testing.T) {
	for _, failure := range []string{"quiesce", "stop"} {
		t.Run(failure, func(t *testing.T) {
			output, err := installerShell(t, `
SERVICE_ACTIVE=1; FAILURE="$1"; INSTALL_DIRECTORY=/install; SERVICE_NAME=yatm.service
service_main_pid() { echo 42; }
run_migrator() { [[ "$FAILURE" != quiesce ]]; }
systemctl() { if [[ "$1" == stop && "$FAILURE" == stop ]]; then return 1; fi; [[ "$1" != is-active || "$FAILURE" == stop ]]; }
restore_previous_service() { echo admission-restored; }
quiesce_and_stop
`, "", failure)
			require.Error(t, err, output)
			require.Contains(t, output, "admission-restored")
		})
	}
}

func TestInstallerWaitsForPreviousServiceRecovery(t *testing.T) {
	output, err := installerShell(t, `
SERVICE_ACTIVE=1; SERVICE_NAME=yatm.service; SCHEMA=current; attempts=0
systemctl() {
  [[ "$1" == restart ]] && return 0
  if [[ "$1" == is-active ]]; then
    attempts=$((attempts + 1))
    [[ "$attempts" -ge 3 ]]
    return
  fi
  return 1
}
ready_process_id() { echo 42; }
sleep() { :; }
restore_previous_service
echo "attempts:$attempts"
`, "")
	require.NoError(t, err, output)
	require.Contains(t, output, "Previous service admission and active state restored")
	require.Contains(t, output, "attempts:3")
}

func TestInstallerBackupFailureStaysExplicitlyIncomplete(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("The supported installer verifies backups with Linux GNU tar")
	}
	root := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(root, "VERSION"), []byte("v0.1.8"), 0o600))
	output, err := installerShell(t, `
INSTALL_DIRECTORY="$1"; CURRENT_VERSION=v0.1.8
begin_attempt
tar() { return 1; }
backup_installation
`, "", root)
	require.Error(t, err, output)
	require.Contains(t, output, "incomplete archive remains")
	require.NotContains(t, output, "Passed: complete backup")
	archives, err := filepath.Glob(filepath.Join(root, ".backup/*/yatm.tar.gz"))
	require.NoError(t, err)
	require.Empty(t, archives)
}

func TestInstallerManagedIdentityIncludesCandidateCommitAndCompleteTrees(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("the supported installer compares managed trees with GNU tar")
	}
	root := t.TempDir()
	installed, candidate := filepath.Join(root, "installed"), filepath.Join(root, "candidate")
	items := []string{"yatm-httpd", "yatm-cli", "yatm-export-library", "yatm-lto-info", "yatm-migrate", "install-release.sh", "frontend", "README.md", "CONTEXT.md", "docs", "VERSION", "COMMIT", "LICENSE", "licenses", "skills", "templates"}
	for _, base := range []string{installed, candidate} {
		for _, item := range items {
			path := filepath.Join(base, item)
			require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o700))
			require.NoError(t, os.WriteFile(path, []byte(item), 0o600))
		}
		require.NoError(t, os.WriteFile(filepath.Join(base, "VERSION"), []byte("v1.0.0-alpha.2"), 0o600))
		require.NoError(t, os.WriteFile(filepath.Join(base, "COMMIT"), []byte("candidate"), 0o600))
	}
	output, err := installerShell(t, `INSTALL_DIRECTORY="$1"; RELEASE_DIRECTORY="$2"; RELEASE_VERSION=v1.0.0-alpha.2; managed_install_matches_candidate`, "", installed, candidate)
	require.NoError(t, err, output)
	require.NoError(t, os.WriteFile(filepath.Join(installed, "frontend"), []byte("stale"), 0o600))
	_, err = installerShell(t, `INSTALL_DIRECTORY="$1"; RELEASE_DIRECTORY="$2"; RELEASE_VERSION=v1.0.0-alpha.2; managed_install_matches_candidate`, "", installed, candidate)
	require.Error(t, err)

	// A legacy release-owned sample means an otherwise identical package still needs replacement.
	require.NoError(t, os.WriteFile(filepath.Join(installed, "config.example.yaml"), []byte("obsolete"), 0o600))
	_, err = installerShell(t, `INSTALL_DIRECTORY="$1"; RELEASE_DIRECTORY="$2"; RELEASE_VERSION=v1.0.0-alpha.2; managed_install_matches_candidate`, "", installed, candidate)
	require.Error(t, err)
}

func TestInstallerCompleteArchiveBackup(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("complete archive metadata comparison requires GNU tar; macOS coverage requires gtar")
	}

	// Preserve ordinary, hidden, linked and nested installation input.
	root := t.TempDir()
	for name, data := range map[string]string{
		"VERSION":                    "v1.0.0-alpha.1\n",
		".hidden":                    "hidden\n",
		"directory with spaces/file": "spaces\n",
		"content":                    "content\n",
		".hidden-directory/file":     "nested\n",
	} {
		path := filepath.Join(root, name)
		require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o700))
		require.NoError(t, os.WriteFile(path, []byte(data), 0o640))
	}
	require.NoError(t, os.Link(filepath.Join(root, "content"), filepath.Join(root, "hard-link")))
	require.NoError(t, os.Symlink("content", filepath.Join(root, "soft-link")))

	// A second archive must not include the first retained archive or scratch directory.
	output, err := installerShell(t, `
INSTALL_DIRECTORY="$1"
CURRENT_VERSION=v1.0.0-alpha.1
begin_attempt
backup_installation
first="$BACKUP_DIRECTORY/yatm.tar.gz"
printf 'changed\n' > "$INSTALL_DIRECTORY/VERSION"
ATTEMPT_DIRECTORY="$(mktemp -d "$INSTALL_DIRECTORY/.backup/second.XXXXXX")"
REPORT_DIRECTORY="$ATTEMPT_DIRECTORY"
WORK_DIRECTORY="$ATTEMPT_DIRECTORY/.work"
mkdir "$WORK_DIRECTORY"
backup_installation
tar -tzf "$first" | grep -Fx './.hidden-directory/file'
! tar -tzf "$first" | grep -q '^./.backup/'
tar -tzf "$BACKUP_DIRECTORY/yatm.tar.gz" | grep -Fx './directory with spaces/file'
[[ "$(tar -xOzf "$first" ./VERSION)" == v1.0.0-alpha.1 ]]
[[ "$(tar -xOzf "$BACKUP_DIRECTORY/yatm.tar.gz" ./VERSION)" == changed ]]
(cd "$BACKUP_DIRECTORY" && sha256sum --check yatm.tar.gz.sha256)
`, "", root)
	require.NoError(t, err, output)
	require.Equal(t, 2, strings.Count(output, "Passed: complete backup content and metadata comparison."))
}

func TestInstallerConfigurationPlanOrdering(t *testing.T) {
	root := t.TempDir()

	// The reviewed plan is created before any stop, rechecked after stopping, then applied only after backup.
	output, err := installerShell(t, `
INSTALL_DIRECTORY="$1"
TMP_DIRECTORY="$1/work"
REPORT_DIRECTORY="$1/report"
mkdir -p "$TMP_DIRECTORY" "$REPORT_DIRECTORY"
LEGACY=0
SERVICE_ACTIVE=0
SCHEMA=current
CONFIG_CHANGED=true
CONFIG_PLAN="$TMP_DIRECTORY/config-plan.json"
run_migrator() {
  echo "migrator:$*"
  case "$*" in
    *config-check*) [[ "$*" == *'-plan-file '* && "$*" == *-service-stopped* ]];;
    *config-apply*) [[ "$*" == *'-plan-file '* && "$*" == *-service-stopped* && "$*" == *--confirm* ]];;
  esac
}
backup_installation() { echo backup; BACKUP_COMPLETE=1; }
upgrade_existing
`, "", root)
	require.NoError(t, err, output)
	check := strings.Index(output, "migrator:-phase config-check")
	backup := strings.Index(output, "backup")
	apply := strings.Index(output, "migrator:-phase config-apply")
	require.GreaterOrEqual(t, check, 0, output)
	require.Greater(t, backup, check, output)
	require.Greater(t, apply, backup, output)
}

func TestInstallerConfigurationCheckFailureStopsBeforeBackup(t *testing.T) {
	root := t.TempDir()

	// Changed reviewed inputs require a fresh plan and must not create an archive or mutate the installation.
	output, err := installerShell(t, `
INSTALL_DIRECTORY="$1"
TMP_DIRECTORY="$1/work"
mkdir "$TMP_DIRECTORY"
SERVICE_ACTIVE=0
SCHEMA=current
CONFIG_PLAN="$TMP_DIRECTORY/config-plan.json"
run_migrator() { [[ "$*" != *config-check* ]]; }
backup_installation() { echo unexpected-backup; }
upgrade_existing
`, "", root)
	require.Error(t, err, output)
	require.NotContains(t, output, "unexpected-backup")
}

func TestInstallerBackupLeavesPreviewsAndRestoreKeepsThem(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("The supported installer verifies backups with Linux GNU tar")
	}

	// Previews are regenerable; the backup omits them and a restore never moves the live directory.
	root := t.TempDir()
	for name, data := range map[string]string{"VERSION": "v1.0.0-alpha.3\n", "work/jobs/1/log": "job\n", "work/previews/aa/asset": "preview\n"} {
		path := filepath.Join(root, name)
		require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o700))
		require.NoError(t, os.WriteFile(path, []byte(data), 0o640))
	}
	output, err := installerShell(t, `
INSTALL_DIRECTORY="$1"
CURRENT_VERSION=v1.0.0-alpha.3
PREVIEW_ROOT=work/previews
begin_attempt
backup_installation
! tar -tzf "$BACKUP_DIRECTORY/yatm.tar.gz" | grep -q '^./work/previews'
tar -tzf "$BACKUP_DIRECTORY/yatm.tar.gz" | grep -Fx './work/jobs/1/log'
[[ "$(< "$BACKUP_DIRECTORY/preview-root")" == work/previews ]]
`, "", root)
	require.NoError(t, err, output)

	// Later changes: a new version, extra files and a newly generated Preview.
	require.NoError(t, os.WriteFile(filepath.Join(root, "VERSION"), []byte("v1.0.0-alpha.4\n"), 0o640))
	require.NoError(t, os.WriteFile(filepath.Join(root, "added"), []byte("new\n"), 0o640))
	require.NoError(t, os.WriteFile(filepath.Join(root, "work/jobs/2"), []byte("new job\n"), 0o640))
	require.NoError(t, os.WriteFile(filepath.Join(root, "work/previews/aa/later"), []byte("later\n"), 0o640))
	inode := func() uint64 {
		info, err := os.Stat(filepath.Join(root, "work/previews"))
		require.NoError(t, err)
		return info.Sys().(*syscall.Stat_t).Ino
	}
	before := inode()

	// A restore runs as its own installer process.
	output, err = installerShell(t, `
INSTALL_DIRECTORY="$1"
verify_service_ownership() { :; }
systemctl() { echo "service:$1"; [[ "$1" != is-active ]] || return 0; }
RESTORE_BACKUP="$(cd "$INSTALL_DIRECTORY/.backup" && echo [0-9]*)"
restore_backup
[[ "$(< "$INSTALL_DIRECTORY/VERSION")" == v1.0.0-alpha.3 ]]
[[ ! -e "$INSTALL_DIRECTORY/added" && ! -e "$INSTALL_DIRECTORY/work/jobs/2" ]]
[[ "$(< "$INSTALL_DIRECTORY/work/jobs/1/log")" == job ]]
[[ "$(< "$INSTALL_DIRECTORY/work/previews/aa/asset")" == preview ]]
[[ "$(< "$INSTALL_DIRECTORY/work/previews/aa/later")" == later ]]
replaced=("$INSTALL_DIRECTORY"/.backup/replaced-*)
[[ "$(< "${replaced[0]}/VERSION")" == v1.0.0-alpha.4 && -f "${replaced[0]}/added" && -f "${replaced[0]}/work/jobs/2" ]]
[[ ! -e "${replaced[0]}/work/previews" ]]
`, "y\n", root)
	require.NoError(t, err, output)
	require.Equal(t, before, inode(), "the live Preview root was moved")
	require.Contains(t, output, "Previews in work/previews stay in place.")
	require.Contains(t, output, "service:stop")
	require.Contains(t, output, "service:start")
	require.Contains(t, output, "Restored v1.0.0-alpha.3")
}

func TestInstallerRestoreRequiresCompleteBackupAndConsent(t *testing.T) {
	// A missing archive, a foreign unit or a declined prompt never stops the service or moves files.
	root := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(root, "VERSION"), []byte("v1.0.0-alpha.3\n"), 0o600))
	output, err := installerShell(t, `
INSTALL_DIRECTORY="$1"
systemctl() { echo "service:$1"; }
mkdir -p "$INSTALL_DIRECTORY/.backup/20261101000000.abcdef"
RESTORE_BACKUP=20261101000000.abcdef
! restore_backup
RESTORE_BACKUP=../outside
! restore_backup
`, "", root)
	require.NoError(t, err, output)
	require.Contains(t, output, "No complete backup named 20261101000000.abcdef")
	require.NotContains(t, output, "service:")

	// A complete backup still requires this installation's own unit and a confirmed, successful stop.
	backup := filepath.Join(root, ".backup", "20261101000000.abcdef")
	require.NoError(t, exec.Command("tar", "-czf", filepath.Join(backup, "yatm.tar.gz"), "-C", root, "VERSION").Run())
	require.NoError(t, exec.Command("sh", "-c", `cd "$1" && sha256sum yatm.tar.gz > yatm.tar.gz.sha256`, "sh", backup).Run())
	for _, test := range []struct{ name, script, input, want string }{
		{"foreign unit", `systemctl() { [[ "$1" != show ]] || { echo /etc/systemd/system/other.service; return; }; echo "service:$1"; }`, "y\n", "outside the installation"},
		{"declined", `verify_service_ownership() { :; }; systemctl() { echo "service:$1"; }`, "n\n", "Restore cancelled"},
		{"stop refused", `verify_service_ownership() { :; }; systemctl() { echo "service:$1"; [[ "$1" != stop ]]; }`, "y\n", "Stopping the service failed"},
	} {
		if test.name == "foreign unit" && runtime.GOOS != "linux" {
			continue // ownership checks use GNU readlink -m
		}
		output, _ := installerShell(t, `
INSTALL_DIRECTORY="$1"
flock() { :; }
`+test.script+`
RESTORE_BACKUP=20261101000000.abcdef
restore_backup
`, test.input, root)
		require.Contains(t, output, test.want, test.name)
		require.NotContains(t, output, "service:daemon-reload", test.name)
		require.FileExists(t, filepath.Join(root, "VERSION"), test.name)
	}

	output, err = installerShell(t, `main --restore-backup 20261101000000.abcdef --version v1.0.0-alpha.3`, "")
	require.Error(t, err)
	require.Contains(t, output, "run alone")
}

func TestInstallerPruneKeepsNewestCompleteBackups(t *testing.T) {
	// Only complete backups count; replaced installations and failed attempts are left for review.
	root := t.TempDir()
	backups := filepath.Join(root, ".backup")
	for _, name := range []string{"20261001000000.aaaaaa", "20261015000000.bbbbbb", "20261101000000.cccccc"} {
		require.NoError(t, os.MkdirAll(filepath.Join(backups, name), 0o700))
		for _, file := range []string{"yatm.tar.gz", "yatm.tar.gz.sha256"} {
			require.NoError(t, os.WriteFile(filepath.Join(backups, name, file), []byte("x"), 0o600))
		}
	}
	require.NoError(t, os.MkdirAll(filepath.Join(backups, "20260901000000.failed"), 0o700))
	require.NoError(t, os.MkdirAll(filepath.Join(backups, "replaced-20261020000000.dddddd"), 0o700))

	// Declining removes nothing.
	script := `
INSTALL_DIRECTORY="$1"
PRUNE_KEEP=1
flock() { :; }
prune_backups
`
	output, err := installerShell(t, script, "n\n", root)
	require.NoError(t, err, output)
	require.Contains(t, output, "Keep: 20261101000000.cccccc")
	require.Contains(t, output, "Remove: 20261015000000.bbbbbb")
	require.Contains(t, output, "left for manual review: replaced-20261020000000.dddddd")
	require.DirExists(t, filepath.Join(backups, "20261001000000.aaaaaa"))

	// The count is decimal and must keep at least one backup.
	for _, keep := range []string{"0", "00", "x"} {
		output, err := installerShell(t, "INSTALL_DIRECTORY=\"$1\"\nflock() { :; }\nPRUNE_KEEP="+keep+"\nprune_backups\n", "y\n", root)
		require.Error(t, err, output)
		require.Contains(t, output, "at least 1")
	}
	output, err = installerShell(t, "INSTALL_DIRECTORY=\"$1\"\nflock() { :; }\nPRUNE_KEEP=08\nprune_backups\n", "n\n", root)
	require.NoError(t, err, output)
	require.Equal(t, 3, strings.Count(output, "Keep: "))

	output, err = installerShell(t, script, "y\n", root)
	require.NoError(t, err, output)
	require.DirExists(t, filepath.Join(backups, "20261101000000.cccccc"))
	require.NoDirExists(t, filepath.Join(backups, "20261015000000.bbbbbb"))
	require.NoDirExists(t, filepath.Join(backups, "20261001000000.aaaaaa"))
	require.DirExists(t, filepath.Join(backups, "20260901000000.failed"))
	require.DirExists(t, filepath.Join(backups, "replaced-20261020000000.dddddd"))
}

func TestInstallerReportsFailureOnceFromSubshells(t *testing.T) {
	// set -E runs the trap inside subshells such as run_migrator; only the main shell reports.
	for _, test := range []struct{ check, want, absent string }{
		{"1", "Check failed; nothing was changed.", "Installation did not complete"},
		{"0", "Installation did not complete. Stage: preflight", "Check failed"},
	} {
		output, err := installerShell(t, `
CHECK_ONLY="$1"
trap 'on_failure "$?"' ERR
(false)
echo unexpected
`, "", test.check)
		require.Error(t, err)
		require.Equal(t, 1, strings.Count(output, test.want), output)
		require.NotContains(t, output, test.absent)
		require.NotContains(t, output, "unexpected")
	}
}
