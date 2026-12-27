package config

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"regexp"
	"slices"

	"github.com/samuelncui/yatm/internal/usertext"
	"github.com/sirupsen/logrus"
	"gopkg.in/yaml.v2"
)

type Config struct {
	Domain      string `yaml:"domain"`
	Listen      string `yaml:"listen"`
	DebugListen string `yaml:"debug_listen"`

	Database struct {
		Dialect string `yaml:"dialect"`
		DSN     string `yaml:"dsn"`
	} `yaml:"database"`

	Paths       Paths    `yaml:"paths"`
	TapeDevices []string `yaml:"tape_devices"`
	DiscDevices []string `yaml:"disc_devices"`
	Scripts     Scripts  `yaml:"scripts"`
	Preview     Preview  `yaml:"preview"`
}

// Paths lists the configured directories; each command maps it onto the package that consumes it.
type Paths struct {
	Work   string        `yaml:"work"`
	Access []AccessRange `yaml:"access"`
	Source string        `yaml:"source,omitempty"`
	Target string        `yaml:"target,omitempty"`
	// DataShardScratch and ParityShardScratch are the scratch directories of Media series.
	DataShardScratch   string `yaml:"data_shard_scratch,omitempty"`
	ParityShardScratch string `yaml:"parity_shard_scratch,omitempty"`
}

// AccessRange is one configured root the service may read and its ignore pattern.
type AccessRange struct {
	Root   string `yaml:"root"`
	Ignore string `yaml:"ignore"`
}

// Scripts names the configured adapter scripts, grouped by the Media kind they serve.
type Scripts struct {
	Tape   TapeScripts   `yaml:"tape"`
	Disc   DiscScripts   `yaml:"disc"`
	Volume VolumeScripts `yaml:"volume"`
}

// TapeScripts are the Tape scripts. Info identifies every LTFS and tar Tape, tar runs Encrypt, and LTFS
// runs them all.
type TapeScripts struct {
	Info    string `yaml:"info"`
	Mount   string `yaml:"mount"`
	Umount  string `yaml:"umount"`
	Format  string `yaml:"format"`
	Encrypt string `yaml:"encrypt"`
}

// DiscScripts are the Disc scripts, used only with Disc devices.
type DiscScripts struct {
	Info   string `yaml:"info"`
	Mount  string `yaml:"mount"`
	Umount string `yaml:"umount"`
	Burn   string `yaml:"burn"`
}

// VolumeScripts are the Volume scripts: Info identifies every Hard disk and a Script group mounts it.
type VolumeScripts struct {
	Info   string        `yaml:"info"`
	Groups []VolumeGroup `yaml:"groups"`
}

// VolumeGroup is a named set of user-owned scripts for a kind of hard disk. Types lists the
// Volume info types it is recommended for; without Format the group cannot format a disk.
type VolumeGroup struct {
	Name   string   `yaml:"name"`
	Types  []string `yaml:"types"`
	Mount  string   `yaml:"mount"`
	Umount string   `yaml:"umount"`
	Format string   `yaml:"format"`
}

// FlatScriptKeys maps each key of the earlier flat scripts layout (v0.1.x and pre-stable v1) to its
// grouped key under scripts. The upgrade rewrites them; the service refuses them.
var FlatScriptKeys = map[string][2]string{
	"encrypt":       {"tape", "encrypt"},
	"mkfs":          {"tape", "format"},
	"mount":         {"tape", "mount"},
	"umount":        {"tape", "umount"},
	"read_info":     {"tape", "info"},
	"disc_info":     {"disc", "info"},
	"disc_mount":    {"disc", "mount"},
	"disc_umount":   {"disc", "umount"},
	"disc_burn":     {"disc", "burn"},
	"volume_info":   {"volume", "info"},
	"volume_groups": {"volume", "groups"},
}

// ErrFlatScripts reports a configuration that still uses the flat scripts layout.
var ErrFlatScripts = errors.New("the scripts are not grouped by Media kind")

var volumeGroupName = regexp.MustCompile(`^[A-Za-z0-9._-]+$`)

// Validate checks the Volume Script groups: unique valid names, mount and umount scripts, one
// recommended group per type, and the Volume info script they depend on.
func (s Scripts) Validate() error {
	groups := s.Volume.Groups
	if len(groups) > 0 && s.Volume.Info == "" {
		return usertext.With(fmt.Errorf("scripts.volume.info is required when scripts.volume.groups is configured"), "The file config.yaml has Script groups but no Volume info script. Set scripts.volume.info.")
	}
	names := make(map[string]struct{}, len(groups))
	recommended := make(map[string]string)
	for index, group := range groups {
		if !volumeGroupName.MatchString(group.Name) {
			return usertext.With(fmt.Errorf("scripts.volume.groups[%d].name %q must match [A-Za-z0-9._-]+", index, group.Name), "A Script group name in config.yaml is not valid. Use only letters, digits, dots, underscores and hyphens.")
		}
		if _, ok := names[group.Name]; ok {
			return usertext.With(fmt.Errorf("scripts.volume.groups name %q is used twice", group.Name), "Two Script groups in config.yaml have the same name. Give each group its own name.")
		}
		names[group.Name] = struct{}{}
		if group.Mount == "" || group.Umount == "" {
			return usertext.With(fmt.Errorf("scripts.volume.groups %q requires mount and umount", group.Name), "A Script group in config.yaml has no mount or umount script. Set both scripts.")
		}
		for _, kind := range group.Types {
			if other, ok := recommended[kind]; ok && other != group.Name {
				return usertext.With(fmt.Errorf("scripts.volume.groups %q and %q are both recommended for type %q", other, group.Name, kind), "The file config.yaml recommends two Script groups for one disk type. Keep the type in one group.")
			}
			recommended[kind] = group.Name
		}
	}
	return nil
}

// Preview configures the derivative root and the Generators the deployment seeds.
type Preview struct {
	Root       string             `yaml:"root"`
	Generators []PreviewGenerator `yaml:"generators,omitempty"`
}

// PreviewGenerator configures one Generator and its extension routes.
type PreviewGenerator struct {
	Kind       string         `yaml:"kind"`
	Extensions []string       `yaml:"extensions"`
	Options    map[string]any `yaml:"options"`
}

func GetConfig(path string) *Config {
	conf, err := Load(path)
	if err != nil {
		panic(usertext.Describe(err))
	}
	logrus.Info("configuration loaded")
	return conf
}

// Load reads configuration without opening databases, contacting the server or logging secrets.
func Load(path string) (*Config, error) {
	// Keep read-only preflight independent of service resources and admission state.
	data, err := os.ReadFile(path)
	if err != nil {
		err = fmt.Errorf("open config file failed, %w", err)
		if errors.Is(err, os.ErrNotExist) {
			return nil, usertext.With(err, "YATM cannot find the configuration file %q. Create the file, or give its path with -config.", path)
		}
		if errors.Is(err, os.ErrPermission) {
			return nil, usertext.With(err, "YATM cannot read the configuration file %q. Give the service permission to read it.", path)
		}
		return nil, err
	}
	return Parse(data)
}

// Parse decodes configuration with the rules the service uses, leaving ownership with the caller. A
// key of the flat scripts layout is refused with ErrFlatScripts, so a configuration the upgrade has not
// regrouped never runs without its scripts.
func Parse(data []byte) (*Config, error) {
	conf := new(Config)
	if err := yaml.NewDecoder(bytes.NewReader(data)).Decode(conf); err != nil {
		return nil, usertext.With(fmt.Errorf("decode config file failed, %w", err), "The configuration file is not valid YAML, or a value has the wrong type. Correct the line in Details.")
	}
	var flat struct {
		Scripts map[string]any `yaml:"scripts"`
	}
	if err := yaml.Unmarshal(data, &flat); err != nil {
		return nil, fmt.Errorf("decode config file failed, %w", err)
	}
	keys := make([]string, 0, len(flat.Scripts))
	for key := range flat.Scripts {
		if _, ok := FlatScriptKeys[key]; ok {
			keys = append(keys, key)
		}
	}
	if len(keys) > 0 {
		slices.Sort(keys)
		grouped := FlatScriptKeys[keys[0]]
		err := fmt.Errorf("invalid config file, %w: scripts.%s belongs at scripts.%s.%s; an upgrade regroups every flat key (yatm-migrate -phase config-plan, then config-apply), or move them as templates/config.example.yaml shows",
			ErrFlatScripts, keys[0], grouped[0], grouped[1])
		return nil, usertext.With(err, "The scripts section of config.yaml uses an old layout. Move each key as templates/config.example.yaml shows.")
	}
	if err := conf.Scripts.Validate(); err != nil {
		return nil, fmt.Errorf("invalid config file, %w", err)
	}
	return conf, nil
}
