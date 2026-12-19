package dockercli

import (
	"encoding/csv"
	"fmt"
	"strconv"
	"strings"

	"github.com/HLABinc/parataro/internal/boxproto"
)

func volume(raw string) (boxproto.Mount, error) {
	var m boxproto.Mount
	parts := strings.Split(raw, ":")
	if len(parts) < 2 || len(parts) > 3 {
		return m, fmt.Errorf("invalid volume specification %q; expected source:destination[:ro|rw]", raw)
	}
	m.Source, m.Destination = parts[0], parts[1]
	if len(parts) == 3 {
		switch parts[2] {
		case "ro":
			m.ReadOnly = true
		case "rw":
		default:
			return m, fmt.Errorf("unsupported volume option %q", parts[2])
		}
	}
	return m, nil
}

func bind(raw string) (boxproto.Mount, error) {
	var m boxproto.Mount
	records, err := csv.NewReader(strings.NewReader(raw)).ReadAll()
	if err != nil || len(records) != 1 {
		return m, fmt.Errorf("invalid --mount specification %q", raw)
	}
	seen := map[string]bool{}
	for _, field := range records[0] {
		key, value, hasValue := strings.Cut(field, "=")
		switch key {
		case "src":
			key = "source"
		case "dst", "target":
			key = "destination"
		case "ro":
			key = "readonly"
		}
		if seen[key] {
			return m, fmt.Errorf("repeated --mount option %q", key)
		}
		seen[key] = true
		switch key {
		case "type":
			if value != "bind" {
				return m, fmt.Errorf("unsupported mount type %q; only bind is supported", value)
			}
		case "source":
			m.Source = value
		case "destination":
			m.Destination = value
		case "readonly":
			m.ReadOnly = true
			if hasValue {
				m.ReadOnly, err = strconv.ParseBool(value)
				if err != nil {
					return m, fmt.Errorf("invalid --mount readonly option %q", value)
				}
			}
		default:
			return m, fmt.Errorf("unsupported --mount option %q", key)
		}
	}
	if !seen["type"] {
		return m, fmt.Errorf("--mount requires type=bind")
	}
	return m, nil
}
