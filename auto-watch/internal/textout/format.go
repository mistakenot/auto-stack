package textout

import (
	"encoding/json"
	"fmt"
	"io"
	"os"
	"reflect"
	"regexp"
	"sort"
	"strconv"
	"strings"

	"github.com/mistakenot/auto-watch/internal/model"
)

func WriteJSON(w io.Writer, value any) error {
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	return enc.Encode(value)
}

func WriteJSONFile(path string, value any) error {
	data, err := json.MarshalIndent(value, "", "  ")
	if err != nil {
		return err
	}
	data = append(data, '\n')
	return os.WriteFile(path, data, 0o644)
}

func Preview(value string) string {
	value = strings.TrimSpace(value)
	value = strings.ReplaceAll(value, "\n", " ")
	value = strings.Join(strings.Fields(value), " ")
	if len(value) <= 80 {
		return value
	}
	return value[:77] + "..."
}

// listIndex matches the index that ends the path of a list entry.
var listIndex = regexp.MustCompile(`\[\d+\]$`)

func FormatValidationErrors(errs []model.ValidationError) string {
	lines := make([]string, 0, len(errs))
	for _, err := range errs {
		// A path that already ends in the field (for example $.default_backend,
		// or $.triggers.daily.tasks[1]) is printed as is, not with the field
		// repeated.
		location := err.Path
		if err.Field != "" && err.Path != err.Field && !strings.HasSuffix(listIndex.ReplaceAllString(err.Path, ""), "."+err.Field) {
			location = err.Path + "." + err.Field
		}
		line := fmt.Sprintf("%s (%s): %s", err.Code, location, err.Message)
		if err.Value != nil {
			line += fmt.Sprintf(" [value=%v]", err.Value)
		}
		lines = append(lines, line)
	}
	return strings.Join(lines, "\n")
}

func FormatEventLine(event *model.EventRecord) string {
	parts := []string{
		event.Timestamp.UTC().Format("2006-01-02T15:04:05Z"),
		event.Level,
		event.EventType,
	}
	if event.ProjectID != "" {
		parts = append(parts, "project="+event.ProjectID)
	}
	if event.TriggerID != "" {
		parts = append(parts, "trigger="+event.TriggerID)
	}
	if event.TaskID != "" {
		parts = append(parts, "task="+event.TaskID)
	}
	if event.RunID != nil {
		parts = append(parts, "run="+strconv.FormatInt(*event.RunID, 10))
	}
	keys := make([]string, 0, len(event.Metadata))
	for key := range event.Metadata {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	for _, key := range keys {
		parts = append(parts, key+"="+formatMetaValue(event.Metadata[key]))
	}
	if event.Message != "" {
		parts = append(parts, fmt.Sprintf("msg=%q", event.Message))
	}
	return strings.Join(parts, " ")
}

// formatMetaValue renders one Event metadata value for a journal line. A nil
// value, or a nil pointer, prints as `null` (never a 0x… address); a non-nil
// pointer is dereferenced to its pointee so an *int reads as its number.
func formatMetaValue(value any) string {
	if value == nil {
		return "null"
	}
	rv := reflect.ValueOf(value)
	if rv.Kind() == reflect.Pointer {
		if rv.IsNil() {
			return "null"
		}
		return fmt.Sprintf("%v", rv.Elem().Interface())
	}
	return fmt.Sprintf("%v", value)
}
