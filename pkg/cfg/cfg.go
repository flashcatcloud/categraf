package cfg

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"strings"

	"github.com/BurntSushi/toml"
	"github.com/koding/multiconfig"
	"github.com/toolkits/pkg/file"
	"gopkg.in/yaml.v3"
)

type ConfigFormat string

const (
	YamlFormat ConfigFormat = "yaml"
	TomlFormat ConfigFormat = "toml"
	JsonFormat ConfigFormat = "json"
)

type ConfigWithFormat struct {
	Config   string       `json:"config"`
	Format   ConfigFormat `json:"format"`
	checkSum string       `json:"-"`
}

func (cwf *ConfigWithFormat) CheckSum() string {
	return cwf.checkSum
}

func (cwf *ConfigWithFormat) SetCheckSum(checkSum string) {
	cwf.checkSum = checkSum
}

func GuessFormat(fpath string) ConfigFormat {
	if strings.HasSuffix(fpath, ".json") {
		return JsonFormat
	}
	if strings.HasSuffix(fpath, ".yaml") || strings.HasSuffix(fpath, ".yml") {
		return YamlFormat
	}
	return TomlFormat
}

var ErrEmptyMain = errors.New("config.toml is empty")

func LoadConfigByDir(configDir string, configPtr any) error {
	return LoadMain(configDir, configPtr, false)
}

func LoadMain(configDir string, configPtr any, rejectEmpty bool) error {
	var (
		tBuf []byte
	)

	loaders := []multiconfig.Loader{
		&multiconfig.TagLoader{},
		&multiconfig.EnvironmentLoader{},
	}

	files, err := file.FilesUnder(configDir)
	if err != nil {
		return fmt.Errorf("failed to list files under: %s : %w", configDir, err)
	}
	s := NewFileScanner()
	for _, fpath := range files {
		switch {
		case strings.HasSuffix(fpath, ".toml"):
			s.Read(path.Join(configDir, fpath))
			if rejectEmpty && fpath == "config.toml" && s.Err() == nil && len(bytes.TrimSpace(s.Data())) == 0 {
				return ErrEmptyMain
			}
			tBuf = append(tBuf, s.Data()...)
			tBuf = append(tBuf, []byte("\n")...)
		case strings.HasSuffix(fpath, ".json"), strings.HasSuffix(fpath, ".yaml"), strings.HasSuffix(fpath, ".yml"):
			data, err := os.ReadFile(path.Join(configDir, fpath))
			if err != nil {
				return err
			}
			if strings.HasSuffix(fpath, ".json") {
				loaders = append(loaders, &multiconfig.JSONLoader{Reader: bytes.NewReader(data)})
			} else {
				loaders = append(loaders, &multiconfig.YAMLLoader{Reader: bytes.NewReader(data)})
			}
		}
		if s.Err() != nil {
			return s.Err()
		}
	}

	if len(tBuf) != 0 {
		loaders = append(loaders, &multiconfig.TOMLLoader{Reader: bytes.NewReader(tBuf)})
	}

	m := multiconfig.DefaultLoader{
		Loader:    multiconfig.MultiLoader(loaders...),
		Validator: multiconfig.MultiValidator(&multiconfig.RequiredValidator{}),
	}
	if err := m.Load(configPtr); err != nil {
		return err
	}
	// Optional strict subtrees inspect the same bytes as the permissive legacy
	// decoder. Do not re-open files during a reload.
	if inspector, ok := configPtr.(interface{ InspectConfigKeys(func(any) error) error }); ok {
		return inspector.InspectConfigKeys(func(dst any) error {
			for _, loader := range loaders {
				var reader io.Reader
				switch l := loader.(type) {
				case *multiconfig.JSONLoader:
					reader = l.Reader
				case *multiconfig.YAMLLoader:
					reader = l.Reader
				case *multiconfig.TOMLLoader:
					reader = l.Reader
				default:
					continue
				}
				if _, err := reader.(*bytes.Reader).Seek(0, io.SeekStart); err != nil {
					return err
				}
				if err := loader.Load(dst); err != nil {
					return err
				}
			}
			return nil
		})
	}
	return nil
}

func LoadConfigs(configs []ConfigWithFormat, configPtr any) error {
	var (
		tBuf, yBuf, jBuf []byte
	)
	loaders := []multiconfig.Loader{
		&multiconfig.TagLoader{},
		&multiconfig.EnvironmentLoader{},
	}
	for _, c := range configs {
		switch c.Format {
		case TomlFormat:
			tBuf = append(tBuf, []byte("\n\n")...)
			tBuf = append(tBuf, []byte(c.Config)...)
		case YamlFormat:
			yBuf = append(yBuf, []byte(c.Config)...)
		case JsonFormat:
			jBuf = append(jBuf, []byte(c.Config)...)
		}
	}

	if len(tBuf) != 0 {
		loaders = append(loaders, &multiconfig.TOMLLoader{Reader: bytes.NewReader(tBuf)})
	}
	if len(yBuf) != 0 {
		loaders = append(loaders, &multiconfig.YAMLLoader{Reader: bytes.NewReader(yBuf)})
	}
	if len(jBuf) != 0 {
		loaders = append(loaders, &multiconfig.JSONLoader{Reader: bytes.NewReader(jBuf)})
	}

	m := multiconfig.DefaultLoader{
		Loader:    multiconfig.MultiLoader(loaders...),
		Validator: multiconfig.MultiValidator(&multiconfig.RequiredValidator{}),
	}
	return m.Load(configPtr)
}

func LoadSingleConfig(c ConfigWithFormat, configPtr any) error {
	loaders := []multiconfig.Loader{
		&multiconfig.TagLoader{},
		&multiconfig.EnvironmentLoader{},
	}

	switch c.Format {
	case TomlFormat:
		loaders = append(loaders, &multiconfig.TOMLLoader{Reader: bytes.NewReader([]byte(c.Config))})
	case YamlFormat:
		loaders = append(loaders, &multiconfig.YAMLLoader{Reader: bytes.NewReader([]byte(c.Config))})
	case JsonFormat:
		loaders = append(loaders, &multiconfig.JSONLoader{Reader: bytes.NewReader([]byte(c.Config))})

	}

	m := multiconfig.DefaultLoader{
		Loader:    multiconfig.MultiLoader(loaders...),
		Validator: multiconfig.MultiValidator(&multiconfig.RequiredValidator{}),
	}
	return m.Load(configPtr)
}

// RootKeys decodes only the top-level keys of a single configuration.
func RootKeys(c ConfigWithFormat) (map[string]any, error) {
	keys := make(map[string]any)
	var err error
	switch c.Format {
	case YamlFormat:
		err = yaml.Unmarshal([]byte(c.Config), &keys)
	case JsonFormat:
		err = json.Unmarshal([]byte(c.Config), &keys)
	default:
		_, err = toml.Decode(c.Config, &keys)
	}
	return keys, err
}
