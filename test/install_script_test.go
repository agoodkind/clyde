package test

import (
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

const (
	releaseBuild      = "build kind: release"
	developmentBuild  = "build kind: development"
	legacyRelease     = "current version:   202612272359-265-bf406f16"
	legacyDevelopment = "current version:   202612272335-264-dbd07e3b-1-gbf406f164"
)

func TestInstallScriptRequiresExplicitSelectionBeforeCurl(t *testing.T) {
	repositoryRoot := installTestRepositoryRoot(t)
	fakeBin := t.TempDir()
	marker := filepath.Join(t.TempDir(), "curl-called")
	installFixture(t, fakeBin, "curl", "curl.sh")

	command := exec.Command("bash", filepath.Join(repositoryRoot, "install.sh"))
	command.Env = installTestEnvironment(fakeBin, "CURL_MARKER="+marker)
	output, err := command.CombinedOutput()
	if err == nil {
		t.Fatal("install.sh without a selection succeeded")
	}

	if !strings.Contains(string(output), "usage:") {
		t.Fatalf("output missing help:\n%s", output)
	}

	if _, err := os.Stat(marker); !os.IsNotExist(err) {
		t.Fatalf("curl ran before selection validation: %v", err)
	}
}

func TestInstallScriptPassesSelectedComponentsAfterDownload(t *testing.T) {
	repositoryRoot := installTestRepositoryRoot(t)

	tests := []struct {
		name   string
		status string
		args   []string
		want   string
	}{
		{
			name: "daemon",
			args: []string{"--daemon"},
			want: "--repo\nagoodkind/clyde\n--binary\nclyde\n--\ninstall\nsetup\n--daemon\n",
		},
		{
			name: "hooks and mcp",
			args: []string{"--hooks", "--mcp"},
			want: "--repo\nagoodkind/clyde\n--binary\nclyde\n--\ninstall\nsetup\n--hooks\n--mcp\n",
		},
		{
			name: "binary only",
			args: []string{"--binary-only"},
			want: "--repo\nagoodkind/clyde\n--binary\nclyde\n",
		},
		{
			name:   "existing release",
			status: releaseBuild,
			args:   []string{"--binary-only"},
			want:   "--repo\nagoodkind/clyde\n--binary\nclyde\n",
		},
		{
			name:   "legacy release",
			status: legacyRelease,
			args:   []string{"--binary-only"},
			want:   "--repo\nagoodkind/clyde\n--binary\nclyde\n",
		},
		{
			name:   "explicit switch",
			status: developmentBuild,
			args:   []string{"--daemon", "--switch-to-release"},
			want:   "--repo\nagoodkind/clyde\n--binary\nclyde\n--\ninstall\nsetup\n--daemon\n",
		},
	}
	for _, test := range tests {
		t.Run(
			test.name,
			func(t *testing.T) {
				fakeBin := t.TempDir()
				argumentsPath := filepath.Join(t.TempDir(), "arguments")
				installFixture(t, fakeBin, "curl", "curl.sh")
				installFixture(t, fakeBin, "installer.sh", "installer.sh")
				if test.status != "" {
					installFixture(t, fakeBin, "clyde", "clyde.sh")
				}

				commandArgs := append(
					[]string{filepath.Join(repositoryRoot, "install.sh")},
					test.args...,
				)
				command := exec.Command("bash", commandArgs...)
				command.Env = installTestEnvironment(
					fakeBin,
					"INSTALL_ARGUMENTS_PATH="+argumentsPath,
					"BUILD_STATUS="+test.status,
				)
				output, err := command.CombinedOutput()
				if err != nil {
					t.Fatalf("install.sh: %v\n%s", err, output)
				}

				body, err := os.ReadFile(argumentsPath)
				if err != nil {
					t.Fatalf("ReadFile arguments: %v", err)
				}

				if string(body) != test.want {
					t.Fatalf("arguments:\n%s\nwant:\n%s", body, test.want)
				}
			},
		)
	}
}

func TestInstallScriptRejectsInvalidSelectionsBeforeCurl(t *testing.T) {
	repositoryRoot := installTestRepositoryRoot(t)

	for _, args := range [][]string{
		{"--unknown"},
		{"--binary-only", "--mcp"},
		{"--switch-to-release"},
	} {
		fakeBin := t.TempDir()
		marker := filepath.Join(t.TempDir(), "curl-called")
		installFixture(t, fakeBin, "curl", "curl.sh")
		commandArgs := append([]string{filepath.Join(repositoryRoot, "install.sh")}, args...)
		command := exec.Command("bash", commandArgs...)
		command.Env = installTestEnvironment(fakeBin, "CURL_MARKER="+marker)
		if output, err := command.CombinedOutput(); err == nil {
			t.Fatalf("install.sh %v succeeded:\n%s", args, output)
		}

		if _, err := os.Stat(marker); !os.IsNotExist(err) {
			t.Fatalf("curl ran for %v: %v", args, err)
		}
	}
}

func TestInstallScriptRefusesReplacementBeforeDownload(t *testing.T) {
	for _, status := range []string{developmentBuild, legacyDevelopment, "unrecognized"} {
		t.Run(
			status,
			func(t *testing.T) {
				fakeBin := t.TempDir()
				installFixture(t, fakeBin, "curl", "curl.sh")
				installFixture(t, fakeBin, "clyde", "clyde.sh")
				marker := filepath.Join(fakeBin, "curl-called")
				script := filepath.Join(installTestRepositoryRoot(t), "install.sh")
				command := exec.Command("bash", script, "--binary-only")
				command.Env = installTestEnvironment(
					fakeBin,
					"CURL_MARKER="+marker,
					"BUILD_STATUS="+status,
				)
				output, err := command.CombinedOutput()
				if err == nil || !strings.Contains(string(output), "--switch-to-release") {
					t.Fatalf("expected release switch guidance, got %v\n%s", err, output)
				}

				if _, err := os.Stat(marker); !os.IsNotExist(err) {
					t.Fatalf("curl ran before the switch decision: %v", err)
				}
			},
		)
	}
}

func TestDevelopmentInstallGuard(t *testing.T) {
	project := t.TempDir()
	root := installTestRepositoryRoot(t)

	for _, name := range []string{"Makefile", "install.sh"} {
		if err := os.Symlink(filepath.Join(root, name), filepath.Join(project, name)); err != nil {
			t.Fatal(err)
		}
	}

	installFixture(t, project, "bootstrap.mk", "bootstrap.mk")

	for _, target := range []string{"install", "deploy", "daemon-reload", "install-hooks"} {
		t.Run(
			target,
			func(t *testing.T) {
				t.Parallel()
				command := installMakeCommand(t, project, releaseBuild, target)
				verifyInstallRefusal(t, command)
			},
		)
	}

	for _, status := range []string{legacyRelease, "unrecognized"} {
		t.Run(
			status,
			func(t *testing.T) {
				t.Parallel()
				verifyInstallRefusal(t, installMakeCommand(t, project, status, "install"))
			},
		)
	}

	t.Run(
		"inherited switch",
		func(t *testing.T) {
			t.Parallel()
			command := installMakeCommand(t, project, releaseBuild, "deploy")
			command.Env = append(command.Env, "SWITCH_TO_DEVELOPMENT=1")
			verifyInstallRefusal(t, command)
		},
	)

	t.Run(
		"override requires an explicit switch",
		func(t *testing.T) {
			t.Parallel()
			command := installMakeCommand(
				t,
				project,
				releaseBuild,
				"deploy",
				"SWITCH_TO_DEVELOPMENT=0",
				"install_check=allowed",
				"INSTALL_TARGETS=",
			)
			verifyInstallRefusal(t, command)
		},
	)

	t.Run(
		"explicit install directory",
		func(t *testing.T) {
			t.Parallel()
			target := t.TempDir()
			installFixture(t, target, "clyde", "clyde.sh")
			command := installMakeCommand(t, project, "", "deploy", "INSTALL_DIR="+target)
			command.Env = append(command.Env, "BUILD_STATUS="+releaseBuild)
			verifyInstallRefusal(t, command)
		},
	)

	for _, test := range []struct {
		name   string
		status string
		args   []string
	}{
		{"fresh", "", nil},
		{"development", developmentBuild, nil},
		{"legacy development", legacyDevelopment, nil},
		{"explicit switch", releaseBuild, []string{"SWITCH_TO_DEVELOPMENT=1"}},
	} {
		t.Run(
			test.name,
			func(t *testing.T) {
				t.Parallel()
				command := installMakeCommand(t, project, test.status, "install", test.args...)
				output, err := command.CombinedOutput()
				if err != nil || !strings.Contains(string(output), "Test install started.") {
					t.Fatalf("expected Make to run install, got %v\n%s", err, output)
				}
			},
		)
	}
}

func installMakeCommand(t *testing.T, project, status, target string, args ...string) *exec.Cmd {
	t.Helper()
	fakeBin := filepath.Join(t.TempDir(), "install path")
	if err := os.Mkdir(fakeBin, 0o700); err != nil {
		t.Fatal(err)
	}

	if status != "" {
		installFixture(t, fakeBin, "clyde", "clyde.sh")
	}

	arguments := []string{target, "SUPERVISOR_FINGERPRINT=fixture", "CERT_ID=fixture"}
	command := exec.Command("make", append(arguments, args...)...)
	command.Dir = project
	command.Env = installTestEnvironment(fakeBin, "BUILD_STATUS="+status)

	return command
}

func verifyInstallRefusal(t *testing.T, command *exec.Cmd) {
	t.Helper()
	output, err := command.CombinedOutput()
	if err == nil || !strings.Contains(string(output), "clyde update apply") ||
		!strings.Contains(string(output), "daemon sandbox") {
		t.Fatalf("expected update and sandbox guidance, got %v\n%s", err, output)
	}

	if strings.Contains(string(output), "Test bootstrap started.") {
		t.Fatalf("Make ran bootstrap before refusing installation:\n%s", output)
	}
}

func installTestRepositoryRoot(t *testing.T) string {
	t.Helper()
	_, filename, _, ok := runtime.Caller(0)
	if !ok {
		t.Fatal("runtime.Caller failed")
	}

	return filepath.Dir(filepath.Dir(filename))
}

func installTestEnvironment(fakeBin string, values ...string) []string {
	environment := []string{
		"PATH=" + fakeBin + ":/usr/bin:/bin",
		"HOME=" + fakeBin,
		"XDG_BIN_HOME=" + fakeBin,
	}

	return append(environment, values...)
}

func installFixture(t *testing.T, dir, name, fixture string) {
	t.Helper()
	source := filepath.Join(installTestRepositoryRoot(t), "test", "testdata", "install", fixture)
	body, err := os.ReadFile(source)
	if err != nil {
		t.Fatal(err)
	}

	if err := os.WriteFile(filepath.Join(dir, name), body, 0o700); err != nil {
		t.Fatal(err)
	}
}
