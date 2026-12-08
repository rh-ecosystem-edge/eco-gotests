package transform

import (
	"fmt"

	"gopkg.in/yaml.v3"
)

// FirmwareSettings reads the settings of the specified worker's HFS from the Git template.
func FirmwareSettings(content, worker string) (map[string]string, error) {
	var hfs struct {
		Kind     string
		Metadata struct{ Name string }
		Spec     struct{ Settings map[string]string }
	}

	if err := yaml.Unmarshal([]byte(content), &hfs); err != nil {
		return nil, fmt.Errorf("read HostFirmwareSettings: %w", err)
	}

	if hfs.Kind != "HostFirmwareSettings" || hfs.Metadata.Name != worker || len(hfs.Spec.Settings) == 0 {
		return nil, fmt.Errorf("expected HostFirmwareSettings for worker %s with nonempty spec.settings", worker)
	}

	return hfs.Spec.Settings, nil
}

// OriginalFirmwareValues returns the pre-apply values of only the attributes that changed.
func OriginalFirmwareValues(old, next map[string]string) (map[string]string, error) {
	if len(old) != len(next) {
		return nil, fmt.Errorf("firmware apply added or removed settings")
	}

	changed := make(map[string]string)

	for key, value := range old {
		current, ok := next[key]
		if !ok {
			return nil, fmt.Errorf("firmware apply removed setting %s", key)
		}

		if current != value {
			changed[key] = value
		}
	}

	if len(changed) == 0 {
		return nil, fmt.Errorf("firmware apply did not change any settings")
	}

	return changed, nil
}
