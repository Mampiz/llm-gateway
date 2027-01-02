package mcp

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
)

// FilterList takes the tools that may not be used out of an answer to
// tools/list. What is not a list of tools, such as an error, stays as it is.
func FilterList(raw []byte, allowed func(tool string) bool) ([]byte, error) {
	answer, err := object(raw, "result")
	if err != nil {
		return nil, err
	}
	result, ok := answer["result"]
	if !ok {
		return raw, nil
	}
	list, err := object(result, "tools", "cacheScope")
	if err != nil {
		return nil, fmt.Errorf("result: %w", err)
	}
	var tools []json.RawMessage
	if err := json.Unmarshal(list["tools"], &tools); err != nil {
		return nil, errors.New("the answer has no list of tools")
	}
	mine := make([]json.RawMessage, 0, len(tools))
	for _, tool := range tools {
		about, err := object(tool, "name")
		if err != nil {
			return nil, fmt.Errorf("a tool: %w", err)
		}
		var name string
		if json.Unmarshal(about["name"], &name) != nil {
			return nil, errors.New("a tool has no name")
		}
		if allowed(name) {
			// Written again, so that the client reads the name that was checked.
			clean, err := json.Marshal(about)
			if err != nil {
				return nil, err
			}
			mine = append(mine, clean)
		}
	}
	if list["tools"], err = json.Marshal(mine); err != nil {
		return nil, err
	}
	// The server may say that everybody gets the same list. Not any more.
	if _, ok := list["cacheScope"]; ok {
		list["cacheScope"] = json.RawMessage(`"private"`)
	}
	if answer["result"], err = json.Marshal(list); err != nil {
		return nil, err
	}
	return json.Marshal(answer)
}

// FilterStream does the same to an answer that comes as server-sent events, and
// calls flush after each one. maxEvent is how long one can be.
func FilterStream(w io.Writer, r io.Reader, maxEvent int, allowed func(tool string) bool, flush func()) error {
	lines := bufio.NewScanner(r)
	lines.Buffer(make([]byte, 0, min(maxEvent, 64<<10)), maxEvent)

	var other, data []string
	size := 0
	for lines.Scan() {
		line := lines.Text()
		if size += len(line); size > maxEvent {
			return bufio.ErrTooLong
		}
		if line != "" {
			if value, ok := strings.CutPrefix(line, "data:"); ok {
				data = append(data, strings.TrimPrefix(value, " "))
			} else if line != "data" {
				other = append(other, line)
			}
			continue
		}

		var event bytes.Buffer
		for _, l := range other {
			event.WriteString(l + "\n")
		}
		if text := strings.Join(data, "\n"); strings.TrimSpace(text) != "" {
			clean, err := FilterList([]byte(text), allowed)
			if err != nil {
				return err
			}
			for _, l := range strings.Split(string(clean), "\n") {
				event.WriteString("data: " + l + "\n")
			}
		} else if len(data) > 0 {
			event.WriteString("data:\n")
		}
		event.WriteString("\n")
		if _, err := w.Write(event.Bytes()); err != nil {
			return err
		}
		flush()
		other, data, size = nil, nil, 0
	}
	// An event without its empty line never happened, for whoever reads it.
	return lines.Err()
}
