package config

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"

	"github.com/sirupsen/logrus"
	"github.com/stretchr/testify/require"
)

func TestLoadIsReadOnlyAndDoesNotLogConfiguration(t *testing.T) {
	// Capture diagnostics while using a syntactically valid secret-bearing configuration.
	var logs bytes.Buffer
	previous := logrus.StandardLogger().Out
	logrus.SetOutput(&logs)
	t.Cleanup(func() { logrus.SetOutput(previous) })
	root := t.TempDir()
	path := filepath.Join(root, "config.yaml")
	data := []byte("database:\n  dialect: sqlite\n  dsn: private-credential-placeholder\npaths:\n  work: ./work\n")
	require.NoError(t, os.WriteFile(path, data, 0600))

	// Inspection and the service wrapper preserve values without creating referenced resources.
	conf, err := Load(path)
	require.NoError(t, err)
	require.Equal(t, "private-credential-placeholder", conf.Database.DSN)
	require.Equal(t, "./work", conf.Paths.Work)
	require.Equal(t, conf, GetConfig(path))
	require.NotContains(t, logs.String(), "private-credential-placeholder")
	entries, err := os.ReadDir(root)
	require.NoError(t, err)
	require.Len(t, entries, 1)
	actual, err := os.ReadFile(path)
	require.NoError(t, err)
	require.Equal(t, data, actual)
}

func TestLoadReportsMissingAndInvalidConfiguration(t *testing.T) {
	// A missing input is an error, not a new empty installation.
	path := filepath.Join(t.TempDir(), "missing.yaml")
	_, err := Load(path)
	require.ErrorIs(t, err, os.ErrNotExist)
	_, err = os.Stat(path)
	require.ErrorIs(t, err, os.ErrNotExist)

	// Decode errors are returned to offline tooling instead of panicking.
	require.NoError(t, os.WriteFile(path, []byte("database: ["), 0600))
	_, err = Load(path)
	require.ErrorContains(t, err, "decode config file failed")
}

func TestLoadReadsEverySection(t *testing.T) {
	// Each section keeps its documented YAML keys.
	path := filepath.Join(t.TempDir(), "config.yaml")
	data := "paths:\n  work: /w\n  access:\n    - root: /a\n      ignore: '*.tmp'\n" +
		"scripts:\n  read_info: /r\n  disc_burn: /b\npreview:\n  root: /p\n  generators:\n    - kind: image\n      extensions: [jpg]\n      options: {quality: 80}\n"
	require.NoError(t, os.WriteFile(path, []byte(data), 0600))
	conf, err := Load(path)
	require.NoError(t, err)
	require.Equal(t, []AccessRange{{Root: "/a", Ignore: "*.tmp"}}, conf.Paths.Access)
	require.Equal(t, "/r", conf.Scripts.ReadInfo)
	require.Equal(t, "/b", conf.Scripts.DiscBurn)
	require.Equal(t, "/p", conf.Preview.Root)
	require.Equal(t, []PreviewGenerator{{Kind: "image", Extensions: []string{"jpg"}, Options: map[string]any{"quality": 80}}}, conf.Preview.Generators)
}

func TestLoadReadsAndValidatesVolumeScriptGroups(t *testing.T) {
	const info = "scripts:\n  volume_info: ./scripts/volume_info\n"
	group := func(name, types, rest string) string {
		return "    - name: " + name + "\n      types: [" + types + "]\n" + rest
	}
	const scripts = "      mount: ./m\n      umount: ./u\n"
	for _, test := range []struct {
		name    string
		data    string
		groups  int
		wantErr string
	}{
		{name: "no group", data: "scripts:\n  mkfs: ./mkfs\n"},
		{name: "a group", groups: 1, data: info + "  volume_groups:\n" + group("ext4", "HDD, SSD", scripts+"      format: ./f\n")},
		{name: "a group without format", groups: 1, data: info + "  volume_groups:\n" + group("ext4", "HDD", scripts)},
		{name: "a group recommended for no type", groups: 1, data: info + "  volume_groups:\n" + group("x", "", scripts)},
		{name: "a type listed twice in one group", groups: 1, data: info + "  volume_groups:\n" + group("a", "HDD, HDD", scripts)},
		{name: "two groups with separate types", groups: 2, data: info + "  volume_groups:\n" + group("a", "HDD", scripts) + group("b.1_x-y", "HM-SMR", scripts)},
		{name: "the same name twice", data: info + "  volume_groups:\n" + group("a", "HDD", scripts) + group("a", "SSD", scripts), wantErr: `"a" is used twice`},
		{name: "a missing name", data: info + "  volume_groups:\n" + group("''", "HDD", scripts), wantErr: "must match"},
		{name: "a name with a slash", data: info + "  volume_groups:\n" + group("a/b", "HDD", scripts), wantErr: "must match"},
		{name: "a name with a space", data: info + "  volume_groups:\n" + group("'a b'", "HDD", scripts), wantErr: "must match"},
		{name: "a missing mount", data: info + "  volume_groups:\n" + group("a", "HDD", "      umount: ./u\n"), wantErr: "requires mount and umount"},
		{name: "a missing umount", data: info + "  volume_groups:\n" + group("a", "HDD", "      mount: ./m\n"), wantErr: "requires mount and umount"},
		{name: "a type recommended twice", data: info + "  volume_groups:\n" + group("a", "HDD, SSD", scripts) + group("b", "SSD", scripts), wantErr: `both recommended for type "SSD"`},
		{name: "groups without volume_info", data: "scripts:\n  volume_groups:\n" + group("a", "HDD", scripts), wantErr: "scripts.volume_info is required"},
	} {
		t.Run(test.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "config.yaml")
			require.NoError(t, os.WriteFile(path, []byte(test.data), 0600))
			conf, err := Load(path)
			if test.wantErr != "" {
				require.ErrorContains(t, err, test.wantErr)
				return
			}
			require.NoError(t, err)
			require.Equal(t, test.groups, len(conf.Scripts.VolumeGroups))
		})
	}
}
