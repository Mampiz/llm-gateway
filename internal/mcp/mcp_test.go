package mcp

import (
	"bytes"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
)

const modern = `"_meta":{"io.modelcontextprotocol/protocolVersion":"2026-07-28"}`

func TestParse(t *testing.T) {
	for name, tc := range map[string]struct{ body, method, tool, wrong string }{
		"a call":               {body: `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"get"}}`, method: "tools/call", tool: "get"},
		"a list":               {body: `{"jsonrpc":"2.0","id":"a","method":"tools/list"}`, method: "tools/list"},
		"a notification":       {body: `{"jsonrpc":"2.0","method":"notifications/initialized"}`, method: "notifications/initialized"},
		"an answer":            {body: `{"jsonrpc":"2.0","id":1,"result":{}}`},
		"the name of a prompt": {body: `{"jsonrpc":"2.0","id":1,"method":"prompts/get","params":{"name":"x"}}`, method: "prompts/get"},
		"a batch":              {body: ` [{"jsonrpc":"2.0","id":1,"method":"ping"}]`, wrong: "batch"},
		"two messages":         {body: `{"jsonrpc":"2.0","id":1,"method":"ping"} {}`, wrong: "after"},
		"no method":            {body: `{"jsonrpc":"2.0","id":1}`, wrong: "no method"},
		"an id that is null":   {body: `{"jsonrpc":"2.0","id":null,"method":"ping"}`, wrong: "id"},
		"another protocol":     {body: `{"id":1,"method":"ping"}`, wrong: "2.0"},
		"null":                 {body: `null`, wrong: "object"},
		"no tool":              {body: `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{}}`, wrong: "name"},
		"no params":            {body: `{"jsonrpc":"2.0","id":1,"method":"tools/call"}`, wrong: "name"},
		"a tool in a list":     {body: `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":["get"]}}`, wrong: "name"},
		"a name in capitals":   {body: `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"get","Name":"drop"}}`, wrong: "Name"},
		"a method in capitals": {body: `{"jsonrpc":"2.0","id":1,"method":"ping","METHOD":"tools/call"}`, wrong: "METHOD"},
	} {
		m, err := Parse([]byte(tc.body))
		switch {
		case tc.wrong != "":
			if err == nil || !strings.Contains(err.Error(), tc.wrong) {
				t.Errorf("%s: %v", name, err)
			}
		case err != nil:
			t.Errorf("%s: %v", name, err)
		case m.Method != tc.method || m.Tool != tc.tool:
			t.Errorf("%s: %+v", name, m)
		}
	}
}

// Whatever a caller writes twice, the server gets once, and it is what was checked.
func TestBytesHasNoSecondReading(t *testing.T) {
	m, err := Parse([]byte(`{"jsonrpc":"2.0","id":1,"method":"ping","method":"tools/call",
		"params":{"name":"x"},"params":{"name":"drop","name":"get","arguments":{"b":1,"a":9007199254740993}}}`))
	if err != nil {
		t.Fatal(err)
	}
	raw, err := m.Bytes()
	if err != nil {
		t.Fatal(err)
	}
	if want := `{"id":1,"jsonrpc":"2.0","method":"tools/call","params":{"arguments":{"b":1,"a":9007199254740993},"name":"get"}}`; string(raw) != want {
		t.Errorf("%s\nwant\n%s", raw, want)
	}
}

func TestCheckHeaders(t *testing.T) {
	call := `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"get ñ",` + modern + `}}`
	old := `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"get ñ"}}`
	good := map[string]string{HeaderVersion: "2026-07-28", HeaderMethod: "tools/call", HeaderName: "=?base64?Z2V0IMOx?="}
	with := func(name, value string) map[string]string {
		h := map[string]string{}
		for k, v := range good {
			h[k] = v
		}
		if h[name] = value; value == "" {
			delete(h, name)
		}
		return h
	}
	for name, tc := range map[string]struct {
		body   string
		header map[string]string
		ok     bool
	}{
		"as it should be":          {call, good, true},
		"another tool":             {call, with(HeaderName, "other"), false},
		"no tool":                  {call, with(HeaderName, ""), false},
		"bad base64":               {call, with(HeaderName, "=?base64?%%?="), false},
		"another method":           {call, with(HeaderMethod, "ping"), false},
		"no method":                {call, with(HeaderMethod, ""), false},
		"an older version outside": {call, with(HeaderVersion, "2025-06-18"), false},
		"no version outside":       {call, with(HeaderVersion, ""), false},
		"no version inside":        {old, good, false},
		"an old client":            {old, map[string]string{HeaderVersion: "2025-06-18"}, true},
		"a very old client":        {old, nil, true},
		"an old client that lies":  {old, map[string]string{HeaderName: "other"}, false},
		"a new notification":       {`{"jsonrpc":"2.0","method":"notifications/cancelled"}`, map[string]string{HeaderVersion: "2026-07-28"}, true},
	} {
		m, err := Parse([]byte(tc.body))
		if err != nil {
			t.Fatal(name, err)
		}
		h := http.Header{}
		for k, v := range tc.header {
			h.Set(k, v)
		}
		if err := m.CheckHeaders(h); (err == nil) != tc.ok {
			t.Errorf("%s: %v", name, err)
		}
	}
	m, _ := Parse([]byte(old))
	if m.CheckHeaders(http.Header{HeaderName: {"=?base64?Z2V0IMOx?=", "other"}}) == nil {
		t.Error("a header that is there twice is accepted")
	}
}

func onlyGet(tool string) bool { return strings.HasPrefix(tool, "get") }

func TestFilterList(t *testing.T) {
	for in, want := range map[string]string{
		`{"id":1,"result":{"tools":[{"name":"get","x":1},{"name":"drop"}],"nextCursor":"n"}}`: `{"id":1,"result":{"nextCursor":"n","tools":[{"name":"get","x":1}]}}`,
		`{"result":{"cacheScope":"public","tools":[{"name":"drop"}]}}`:                        `{"result":{"cacheScope":"private","tools":[]}}`,
		`{"error":{"code":1}}`:                                `{"error":{"code":1}}`,
		`{"result":{"tools":[{"name":"drop","name":"get"}]}}`: `{"result":{"tools":[{"name":"get"}]}}`,
		`{"result":{"tools":[{"title":"no name"}]}}`:          "",
		`{"result":{"tools":{"name":"get"}}}`:                 "",
		`{"result":{"Tools":[{"name":"drop"}],"tools":[]}}`:   "",
		`{"result":{}}`: "",
		`[]`:            "",
	} {
		got, err := FilterList([]byte(in), onlyGet)
		if (err != nil) != (want == "") || string(got) != want {
			t.Errorf("%s\n got %s %v\nwant %s", in, got, err, want)
		}
	}
}

func TestFilterStream(t *testing.T) {
	in := ": hello\n\nid: 1\ndata:\n\nevent: message\r\ndata: {\"result\":{\"tools\":[\r\ndata: {\"name\":\"drop\"},{\"name\":\"get\"}]}}\r\n\r\ndata: {\"cut\":"
	want := ": hello\n\nid: 1\ndata:\n\nevent: message\ndata: {\"result\":{\"tools\":[{\"name\":\"get\"}]}}\n\n"
	var out bytes.Buffer
	flushes := 0
	if err := FilterStream(&out, strings.NewReader(in), 1000, onlyGet, func() { flushes++ }); err != nil || out.String() != want || flushes != 3 {
		t.Errorf("%q %v, %d flushes", out.String(), err, flushes)
	}
	for _, long := range []string{"data: " + strings.Repeat("x", 2000) + "\n\n", strings.Repeat("data: x\n", 2000)} {
		if FilterStream(&out, strings.NewReader(long), 1000, onlyGet, func() {}) == nil {
			t.Error("an event without an end is kept in memory")
		}
	}
}

// What goes out has one reading, and it is the one that was checked.
func FuzzParse(f *testing.F) {
	f.Add([]byte(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"get","NAME":"drop",` + modern + `}}`))
	f.Add([]byte(`{"jsonrpc":"2.0","id":1,"method":"ping","method":"tools/call","params":{"name":"a","name":"b"}}`))
	f.Fuzz(func(t *testing.T, body []byte) {
		m, err := Parse(body)
		if err != nil {
			return
		}
		raw, err := m.Bytes()
		if err != nil {
			t.Fatal(err)
		}
		// This reader does not care about the case, as some servers do.
		var loose struct {
			Method string
			Params struct{ Name any }
		}
		if err := json.Unmarshal(raw, &loose); err != nil {
			return
		}
		if loose.Method != m.Method || m.Method == MethodCall && loose.Params.Name != m.Tool {
			t.Errorf("%q: checked %q %q, and the server reads %q %q", body, m.Method, m.Tool, loose.Method, loose.Params.Name)
		}
	})
}
