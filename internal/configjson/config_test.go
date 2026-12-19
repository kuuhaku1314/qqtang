package configjson

import (
	"strings"
	"testing"
)

func TestDecodeSingleConfig(t *testing.T) {
	var config struct{ Enabled bool }
	for _, input := range []string{"", "null", "[]", `{"Enabeld":true}`, `{"Enabled":true} {}`, `{"Enabled":true}x`} {
		if err := Decode(strings.NewReader(input), &config); err == nil || config.Enabled {
			t.Errorf("accepted or applied invalid config %q", input)
		}
	}
	if err := Decode(strings.NewReader(`{"Enabled":true}  `), &config); err != nil || !config.Enabled {
		t.Fatalf("valid config: %v", err)
	}
}
