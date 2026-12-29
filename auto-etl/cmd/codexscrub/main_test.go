package main

import (
	"encoding/json"
	"strings"
	"testing"
)

// realID is an invented id in the shape of a real one. Never paste a real id
// here.
const realID = "0f1e2d3c-4b5a-7968-8776-655443322110"

func scrubLine(t *testing.T, s *scrubber, in string) (map[string]any, string) {
	t.Helper()
	dec := json.NewDecoder(strings.NewReader(in))
	dec.UseNumber()
	var m map[string]any
	if err := dec.Decode(&m); err != nil {
		t.Fatal(err)
	}
	out := s.object("", m, false)
	return out, marshal(out)
}

func mustNotContain(t *testing.T, got string, leaks ...string) {
	t.Helper()
	for _, leak := range leaks {
		if strings.Contains(got, leak) {
			t.Errorf("leaked %q in %s", leak, got)
		}
	}
}

func mustContain(t *testing.T, got string, wants ...string) {
	t.Helper()
	for _, want := range wants {
		if !strings.Contains(got, want) {
			t.Errorf("lost %s in %s", want, got)
		}
	}
}

func TestUnknownStringsAreScrubbedAndEnumsKept(t *testing.T) {
	_, got := scrubLine(t, newScrubber("t"), `{"type":"response_item","payload":{"type":"message","role":"user","secret_new_field":"hunter2","content":[{"type":"input_text","text":"my private prompt"}]}}`)
	mustNotContain(t, got, "hunter2", "private prompt")
	mustContain(t, got, `"type":"response_item"`, `"role":"user"`, `"type":"input_text"`)
}

func TestKeepKeysHoldOnlyKnownEnumValues(t *testing.T) {
	_, got := scrubLine(t, newScrubber("t"), `{"payload":{"type":"build-host-07","status":"ghp_abcdefghijklmnopqrstuvwxyz0123456789","source":"10.1.2.3:8080","reason":"1999-01-01T10:00:00Z","model":"private-deployment","cli_version":"internal-build","kind":["alice","bob"]}}`)
	mustNotContain(t, got, "build-host-07", "ghp_", "10.1.2.3", "1999-01-01", "private-deployment", "internal-build", "alice", "bob")
	mustContain(t, got, `"model":"model-1"`)
}

func TestIDsAreRemappedConsistentlyIncludingKeys(t *testing.T) {
	s := newScrubber("t")
	call, c1 := scrubLine(t, s, `{"payload":{"type":"function_call","name":"wait_agent","call_id":"call_abc","arguments":"{\"targets\":[\"`+realID+`\"]}"}}`)
	outp, c2 := scrubLine(t, s, `{"payload":{"type":"function_call_output","call_id":"call_abc","output":"{\"status\":{\"`+strings.ToUpper(realID)+`\":{\"completed\":\"done text\"}}}"}}`)
	mustNotContain(t, strings.ToLower(c1+c2), realID, "done text")
	fake := s.ids[realID]
	if fake == "" {
		t.Fatal("id was not remapped")
	}
	mustContain(t, c1, fake)
	mustContain(t, c2, fake)
	a := call["payload"].(map[string]any)["call_id"]
	b := outp["payload"].(map[string]any)["call_id"]
	if a != b || a == "call_abc" {
		t.Errorf("call ids %v and %v must match and be remapped", a, b)
	}
}

func TestIDsDoNotCollideAcrossFixtures(t *testing.T) {
	a, b := newScrubber("legacy-edit"), newScrubber("legacy-mcp")
	if a.id("id", realID) == b.id("id", realID) || a.id("call_id", "call_1") == b.id("call_id", "call_1") {
		t.Error("two fixtures produced the same placeholder id")
	}
}

func TestDataContextKeepsNothingByDefault(t *testing.T) {
	_, got := scrubLine(t, newScrubber("t"), `{"payload":{"type":"mcp_tool_call_end","invocation":{"server":"private_server","tool":"list_things","arguments":{"repository_full_name":"acme/secret","issue_number":4521,"type":"build-host-07","limit":50}},"result":{"Ok":{"structuredContent":{"items":[{"customer_name":"Alice","account_id":99812,"status":"vip-tier"}]}}}}}`)
	mustNotContain(t, got, "private_server", "list_things", "repository_full_name", "acme", "4521", "build-host-07", "customer_name", "Alice", "99812", "vip-tier", "account_id")
	mustContain(t, got, `"type":"mcp_tool_call_end"`)
}

func TestToolArgumentsKeepOwnKeysAndNumbers(t *testing.T) {
	_, got := scrubLine(t, newScrubber("t"), `{"payload":{"type":"function_call","name":"exec_command","call_id":"c1","arguments":"{\"cmd\":\"cat ~/.ssh/id_rsa\",\"workdir\":\"/home/someone/app\",\"yield_time_ms\":1000,\"pid\":4242}"}}`)
	mustNotContain(t, got, "id_rsa", "someone", "4242", "pid")
	mustContain(t, got, `\"cmd\":\"cmd-1\"`, `\"yield_time_ms\":1000`, `\"workdir\":\"/work/project\"`)
}

func TestSameCommandMapsToOnePlaceholderAndCommitsStayCommits(t *testing.T) {
	s := newScrubber("t")
	first := s.cmd("ls -la /home/someone")
	_ = s.cmd("pwd")
	if again := s.cmd("ls -la /home/someone"); again != first {
		t.Error("one command mapped to two placeholders")
	}
	got := s.cmd(`git -C /home/someone/app commit -m "secret plan"`)
	if !strings.HasPrefix(got, "git commit ") || strings.Contains(got, "secret") || strings.Contains(got, "someone") {
		t.Errorf("commit command became %q", got)
	}
}

func TestRelativeAndAbsolutePathsOfOneFileAgree(t *testing.T) {
	s := newScrubber("t")
	s.cwd = "/home/someone/app"
	rel, abs := s.path("notes/todo.md"), s.path("/home/someone/app/notes/todo.md")
	if abs != "/work/project/"+rel {
		t.Errorf("relative %q and absolute %q do not name the same file", rel, abs)
	}
	if out := s.path("/etc/clientx.secret1"); !strings.HasPrefix(out, "/work/outside/file_") || strings.Contains(out, "secret") {
		t.Errorf("outside path became %q", out)
	}
}

func TestPatchKeepsStructureAndReplacesPaths(t *testing.T) {
	s := newScrubber("t")
	s.cwd = "/home/someone/app"
	got := s.patch("*** Begin Patch\n*** Update File: /home/someone/app/main.go\n*** Move to: /home/someone/app/cmd.go\n@@ func secret()\n-old secret\n+new secret\n*** Add File: notes/todo.md\n+private\n*** End Patch")
	want := "*** Begin Patch\n*** Update File: /work/project/file_1.go\n*** Move to: /work/project/file_2.go\n@@\n-line\n+line\n*** Add File: file_3.md\n+line\n*** End Patch"
	if got != want {
		t.Errorf("patch:\n got %q\nwant %q", got, want)
	}
}

func TestScriptIsRebuiltFromItsToolCalls(t *testing.T) {
	s := newScrubber("t")
	s.cwd = "/home/someone"
	got := s.script(`text(await tools.apply_patch("*** Begin Patch\n*** Add File: /home/someone/x.txt\n+hi\n*** End Patch"));` + "\n" + `text(await tools.exec_command({cmd:"cat /home/someone/x.txt"}));`)
	mustNotContain(t, got, "someone")
	mustContain(t, got, `*** Add File: /work/project/file_1.txt`, `tools.exec_command({cmd:"cmd-1"})`)
}

func TestToolOutputKeepsExitCodeAndDropsBody(t *testing.T) {
	got := newScrubber("t").outputText("Command: /bin/bash -lc 'cat secrets'\nChunk ID: ab12\nWall time: 0.5 seconds\nProcess exited with code 3\nOriginal token count: 9\nOutput:\nAPI_KEY=abc\n")
	mustNotContain(t, got, "API_KEY", "secrets")
	mustContain(t, got, "Process exited with code 3")
}

func TestGitToolNamesAndAccountNumbers(t *testing.T) {
	_, got := scrubLine(t, newScrubber("t"), `{"payload":{"git":{"repository_url":"https://x-access-token:tok@github.com/o/r.git","branch":"feature/secret","commit_hash":"abc123"},"name":"mcp__private_server__do_thing","cwd":"/home/someone/src","rate_limits":{"plan_type":"plan-x","has_credits":true,"unlimited":true,"primary":{"used_percent":37.5,"resets_at":1790000000},"model_context_window":123456},"content_item_kinds":["user.text","Internal Thing"]}}`)
	mustNotContain(t, got, "tok@", "github.com", "feature/secret", "abc123", "private_server", "someone", "37.5", "plan-x", "1790000000", "123456", `"has_credits":true`, `"unlimited":true`, "Internal Thing")
	mustContain(t, got, `"user.text"`, `"used_percent":0`)
}
