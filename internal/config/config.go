package config

import (
	"fmt"
	"os"
	"regexp"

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
}

// AccessRange is one configured root the service may read and its ignore pattern.
type AccessRange struct {
	Root   string `yaml:"root"`
	Ignore string `yaml:"ignore"`
}

// Scripts names the configured Tape, Disc and Volume adapter scripts.
type Scripts struct {
	Encrypt  string `yaml:"encrypt"`
	Mkfs     string `yaml:"mkfs"`
	Mount    string `yaml:"mount"`
	Umount   string `yaml:"umount"`
	ReadInfo string `yaml:"read_info"`

	DiscMount  string `yaml:"disc_mount"`
	DiscUmount string `yaml:"disc_umount"`
	DiscInfo   string `yaml:"disc_info"`
	DiscBurn   string `yaml:"disc_burn"`

	VolumeInfo   string        `yaml:"volume_info"`
	VolumeGroups []VolumeGroup `yaml:"volume_groups"`
}

// VolumeGroup is a named set of user-owned scripts for a kind of hard disk. Types lists the
// volume_info types it is recommended for; without Format the group cannot format a disk.
type VolumeGroup struct {
	Name   string   `yaml:"name"`
	Types  []string `yaml:"types"`
	Mount  string   `yaml:"mount"`
	Umount string   `yaml:"umount"`
	Format string   `yaml:"format"`
}

var volumeGroupName = regexp.MustCompile(`^[A-Za-z0-9._-]+$`)

// Validate checks the Volume Script groups: unique valid names, mount and umount scripts, one
// recommended group per type, and the volume_info script they depend on.
func (s Scripts) Validate() error {
	if len(s.VolumeGroups) > 0 && s.VolumeInfo == "" {
		return fmt.Errorf("scripts.volume_info is required when scripts.volume_groups is configured")
	}
	names := make(map[string]struct{}, len(s.VolumeGroups))
	recommended := make(map[string]string)
	for index, group := range s.VolumeGroups {
		if !volumeGroupName.MatchString(group.Name) {
			return fmt.Errorf("scripts.volume_groups[%d].name %q must match [A-Za-z0-9._-]+", index, group.Name)
		}
		if _, ok := names[group.Name]; ok {
			return fmt.Errorf("scripts.volume_groups name %q is used twice", group.Name)
		}
		names[group.Name] = struct{}{}
		if group.Mount == "" || group.Umount == "" {
			return fmt.Errorf("scripts.volume_groups %q requires mount and umount", group.Name)
		}
		for _, kind := range group.Types {
			if other, ok := recommended[kind]; ok && other != group.Name {
				return fmt.Errorf("scripts.volume_groups %q and %q are both recommended for type %q", other, group.Name, kind)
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
		panic(err)
	}
	logrus.Info("configuration loaded")
	return conf
}

// Load reads configuration without opening databases, contacting the server or logging secrets.
func Load(path string) (*Config, error) {
	// Keep read-only preflight independent of service resources and admission state.
	cf, err := os.Open(path)
	if err != nil {
		return nil, fmt.Errorf("open config file failed, %w", err)
	}
	defer cf.Close()

	// Decode with the same rules used by the service, leaving ownership with the caller.
	conf := new(Config)
	if err := yaml.NewDecoder(cf).Decode(conf); err != nil {
		return nil, fmt.Errorf("decode config file failed, %w", err)
	}
	if err := conf.Scripts.Validate(); err != nil {
		return nil, fmt.Errorf("invalid config file, %w", err)
	}
	return conf, nil
}
