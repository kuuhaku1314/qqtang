// Package configjson reads a single server configuration object.
package configjson

import (
	"encoding/json"
	"fmt"
	"io"
	"os"
)

func Load[T any](path string, target *T) error {
	file, err := os.Open(path)
	if err != nil {
		return err
	}
	defer file.Close()
	if err := Decode(file, target); err != nil {
		return fmt.Errorf("%s: %w", path, err)
	}
	return nil
}

func Decode[T any](reader io.Reader, target *T) error {
	decoder := json.NewDecoder(reader)
	decoder.DisallowUnknownFields()
	var value *T
	if err := decoder.Decode(&value); err != nil {
		return err
	}
	if value == nil {
		return fmt.Errorf("expected a configuration object, got null")
	}
	if err := decoder.Decode(new(any)); err != io.EOF {
		return fmt.Errorf("unexpected content after configuration object")
	}
	*target = *value
	return nil
}
