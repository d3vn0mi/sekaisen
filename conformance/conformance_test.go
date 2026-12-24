package conformance

import (
	"cmp"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// The conformance suite: each case's pipeline, run against its script, must
// write exactly the lines of its expected.jsonl, the last of which is the
// run's final status and the virtual time it took.

const casesDir = "cases"

// caseNames are the folders under cases/, sorted.
func caseNames(t *testing.T) []string {
	t.Helper()
	entries, err := os.ReadDir(casesDir)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, e := range entries {
		if e.IsDir() {
			names = append(names, e.Name())
		}
	}
	slices.Sort(names)
	return names
}

// The list is pinned, so a missing folder cannot pass as a full run; a new case
// means a new name here.
func TestSuiteHasEveryCase(t *testing.T) {
	want := []string{
		"cancel",
		"cancel-at-gate",
		"continuation",
		"fix-loop-cap",
		"gate-timeout",
		"happy",
		"input-required",
		"lost-retry",
		"poll-gate",
		"supervisor-budget",
		"supervisor-exhausted",
		"supervisor-resume",
		"supervisor-rewind",
		"usage-pause",
	}
	if got := caseNames(t); !slices.Equal(got, want) {
		t.Fatalf("cases = %q, want %q", got, want)
	}
}

func TestConformance(t *testing.T) {
	for _, name := range caseNames(t) {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			dir := filepath.Join(casesDir, name)
			got, err := runCase(t.Context(), dir)
			if err != nil {
				t.Fatalf("case %s: %v", name, err)
			}
			data, err := os.ReadFile(filepath.Join(dir, "expected.jsonl")) //nolint:gosec // a case folder of this package
			if err != nil {
				t.Fatal(err)
			}
			if diff := firstDifference(name, got, expectedLines(data)); diff != "" {
				t.Fatal(diff)
			}
		})
	}
}

// caseFile is a file under cases/, by its slash-separated path from there,
// and the hex SHA-256 of its bytes.
type caseFile struct{ path, sha256 string }

// caseFiles pins the SHA-256 of every file under each case. An edited case
// fails here until this table changes with it, so the edit shows in review
// as a change to this test, to be settled in docs/format.md first.
var caseFiles = []caseFile{
	{"cancel-at-gate/briefs/draft.md", "b637191abcee41f1c0ca22c99b2480c89122c505debfc90908b604f678cdc98d"},
	{"cancel-at-gate/expected.jsonl", "906b1c7a6864dca5ff3bdf229dec4392ef554fe4a212a0a92e3987197d12efd8"},
	{"cancel-at-gate/pipeline.yaml", "bccee40c9ca2edbae3d16f3a41f0b09465f1960069c8f01afc4d35ca7acc0de7"},
	{"cancel-at-gate/script.yaml", "5453658c4000d4bc6396d61115dd60fbeef2eddf4f462d51820a7dd30e2f7705"},
	{"cancel/briefs/draft.md", "b637191abcee41f1c0ca22c99b2480c89122c505debfc90908b604f678cdc98d"},
	{"cancel/briefs/publish.md", "f06e04347cb88dcb7da6ff1e41aeed7c2b6ab33c20085fb66e18779eea372af1"},
	{"cancel/expected.jsonl", "ad2ea4cdf9cbc00339b38aff83982003c3790e0b25c855bbacd8f753df6c4d16"},
	{"cancel/pipeline.yaml", "1402afe015118265518b518a045d136edc48ebe0a935939c3ed25ec527d5b756"},
	{"cancel/script.yaml", "ce0f6f73ca17230e6ae7738959417e662ccb2cd9356a90bd40356596325020fd"},
	{"continuation/briefs/draft.md", "cf0f65ac281709ea7b17bc19b24ac7e6567aa578270000ad04d904efe758875a"},
	{"continuation/expected.jsonl", "3de418b4011405955b6be1c634d80cefd92413fafcb0d1d8c5f34f8dec5bb016"},
	{"continuation/pipeline.yaml", "d3ed715e068622a7024906f48e61cf38057926d3bcb25b5e1d9eaf68a2ef3b40"},
	{"continuation/script.yaml", "e92a1ded69cbc12257c801653e91f4687a3d3eb562cfda135d9be891036c5889"},
	{"fix-loop-cap/briefs/check.md", "a9b5beaf840c4828be590c015ae1e5083664bb3788d858c00ca37327a59ca473"},
	{"fix-loop-cap/briefs/draft.md", "b4803e293fad484f83a3e8fe5791cf85856e0f13c5cf1f5bd1bfaecf04072a30"},
	{"fix-loop-cap/expected.jsonl", "3f92759cc878bd28ed7e9fc46dc5f425f1c7a5b8ff6ac73859da0dd20b8e10ec"},
	{"fix-loop-cap/pipeline.yaml", "d1df358258c058f35130402ab16880a4ad82b504af451e56b68495740747822d"},
	{"fix-loop-cap/script.yaml", "e156642396d3007e4edd6cda363bf46762b471f227df5cf5797b0d048a0a9d13"},
	{"gate-timeout/expected.jsonl", "f26fa14bdf3ed7187f1e903ab7c40b6b8ddc3fd09dd29a79f3126577cd8e1b70"},
	{"gate-timeout/pipeline.yaml", "9783e6436881f6892fe9beaf14bcbbe1722369068e82964bb7bb8c2d3703522d"},
	{"gate-timeout/script.yaml", "aa73756cc238a72f4a083cf352791d9cad88e5803852c76b3a5035e8473a4aaa"},
	{"happy/briefs/draft.md", "2175a7242b5482bc72dbc19b0a701b2da7988b8b916f76352f84ecad26b4a222"},
	{"happy/briefs/publish.md", "1587c405a411911d74606aa4e108d4a5cd046ce4ed04e3443def233cbf8bfbd3"},
	{"happy/expected.jsonl", "394eb4a499887452d8342dfa179cff7d5b930cf8d052b6c5be9c8a74c4c4580e"},
	{"happy/pipeline.yaml", "f731d90268322f8183a1e92b7711558a52b4be0887a2e998b6fdb3a306029a8f"},
	{"happy/script.yaml", "69fec067bd3cd71e31708211bafd045aa975cee3cc3925d10e0d0c5527f27f57"},
	{"input-required/briefs/draft.md", "b637191abcee41f1c0ca22c99b2480c89122c505debfc90908b604f678cdc98d"},
	{"input-required/expected.jsonl", "4a01cf7073230029a2a4ecba00f046a5e4d58bcd459dbe948ba8a6879961c40d"},
	{"input-required/pipeline.yaml", "d2a8bfc051f46244f6ecfd3cf10813cd9f7db8108c4242faed1d1405233024d1"},
	{"input-required/script.yaml", "ddbf5cdb96c92c34da0132b48d0c5dc90ec8076b6faecc9e40a587418fd53e32"},
	{"lost-retry/briefs/check.md", "a9b5beaf840c4828be590c015ae1e5083664bb3788d858c00ca37327a59ca473"},
	{"lost-retry/briefs/draft.md", "b637191abcee41f1c0ca22c99b2480c89122c505debfc90908b604f678cdc98d"},
	{"lost-retry/expected.jsonl", "5d5a61beb1f578df68b0dedc1a5792b1246c008431fadfa0c8e267f08e5a5110"},
	{"lost-retry/pipeline.yaml", "3b4329720d6c0771837a785592e9e5030518b305899cafd29976bd6d62f1bfb5"},
	{"lost-retry/script.yaml", "af1b13f8ad9269efd1eed745a4f474d4f95cd75b59d8f552a8e693103baa09a9"},
	{"poll-gate/expected.jsonl", "abce6f77e4b1015f3e78d25f8448826f6ccf39ab3494b47a453db4ed7aa45eae"},
	{"poll-gate/pipeline.yaml", "f3845fa41ede59c7465a7bd58e588590347594709b864d34a15be9ab33ec6379"},
	{"poll-gate/script.yaml", "364d1e369b5d8e3231269e485bbe1712ced7f9e7e45039856976793d9c94e5d2"},
	{"supervisor-budget/briefs/build.md", "90d8d640289622f6013ff36f4cc29711cea298861146002bcf38194a6eeb0809"},
	{"supervisor-budget/briefs/operate.md", "cc5749dd727ce73bd6d96c92c5e65c47457e8eda7a6e5ded4354cb412680ccd8"},
	{"supervisor-budget/expected.jsonl", "cc4d24c38f963968c013ad3794404a51da9b133cf5e42f61b49a8f981fc43071"},
	{"supervisor-budget/pipeline.yaml", "e06e1704a5a5695432d66dc7c549de5f27b9d58794196f9021c539196412ac59"},
	{"supervisor-budget/script.yaml", "d8be78a28f9d583edbaec8ffd2d64e484fe51acc914162b59599adcbf8dd1ad3"},
	{"supervisor-exhausted/briefs/build.md", "90d8d640289622f6013ff36f4cc29711cea298861146002bcf38194a6eeb0809"},
	{"supervisor-exhausted/briefs/operate.md", "761a08adf4fc1a155ddfa4cb69a6ac642abab045dca506cd756e82a01a5b8822"},
	{"supervisor-exhausted/expected.jsonl", "b900efb1099f9257af69faf9a074f3bc4650d6364ad3d73a7a512a9eb70a2ad0"},
	{"supervisor-exhausted/pipeline.yaml", "c6401fa422b6ddc9e176b986df17f402ce5927b79e222d0de98e2d72da899913"},
	{"supervisor-exhausted/script.yaml", "df38d7a9fd3053465e814753a2ad4fb1b512ab4f4b0c6c436446df8142d1b1ea"},
	{"supervisor-resume/briefs/build.md", "90d8d640289622f6013ff36f4cc29711cea298861146002bcf38194a6eeb0809"},
	{"supervisor-resume/briefs/operate.md", "330b5f915df420d90a47b65fac6646827834e267ca90a7e652b7e6ac5955c4a6"},
	{"supervisor-resume/expected.jsonl", "a0b73d6f73d85cdc9737210c47b9ff19d0ca8435fb927863b67723554a277110"},
	{"supervisor-resume/pipeline.yaml", "59b70c35ec56f8c26b1158d959eb2cfda0b98321379197ac6ffd2785cb768a12"},
	{"supervisor-resume/script.yaml", "4e2a325dc216efc7b3fd3f55536cb4917d8b34b3c542d68731de9eef9341d8ea"},
	{"supervisor-rewind/briefs/build.md", "cf19511c8fe1c546ec6f8079c237f985beec86cfc3a428e9f60014cfb089387c"},
	{"supervisor-rewind/briefs/operate.md", "84c57f466b965e863c5e9c65a576f86dd3856027711fcae21813c12559e3b60b"},
	{"supervisor-rewind/briefs/plan.md", "84a83e86a211887176ca059872e84329d5527397b01303c8ea3ab407a6af977d"},
	{"supervisor-rewind/expected.jsonl", "2758d6b67664165d246eb1edc66af40743d3646f8567aa69176b0999e5f9cccb"},
	{"supervisor-rewind/pipeline.yaml", "b89c1ba28bfb876c61b30f46405b919d6b9f230141054f92e989233d2f14c53c"},
	{"supervisor-rewind/script.yaml", "d6e3dde6a9fcdee32a826759fecf63d204f5f211467bae261d7e4d5d2d027693"},
	{"usage-pause/briefs/draft.md", "b637191abcee41f1c0ca22c99b2480c89122c505debfc90908b604f678cdc98d"},
	{"usage-pause/expected.jsonl", "f351e4644c1e57cb04bdcd587d897688e6f8990854832480ad65d0ac342e3850"},
	{"usage-pause/pipeline.yaml", "16c9738b9fe7d5380cd50964c54828336ae7a369e444925015717420fc5db656"},
	{"usage-pause/script.yaml", "1940563da127f88a65e37c83a20dfc78ce9a89b2ee9864f473de62bb18e667a6"},
}

func TestCaseFilesUnchanged(t *testing.T) {
	got, err := hashCaseFiles(casesDir)
	if err != nil {
		t.Fatal(err)
	}
	if diff := firstFileDifference(got, caseFiles); diff != "" {
		t.Fatalf("%s\na case changes only after docs/format.md does; never edit expected.jsonl to match the engine", diff)
	}
}

// hashCaseFiles lists every file under dir with its hash, sorted by path.
func hashCaseFiles(dir string) ([]caseFile, error) {
	var out []caseFile
	err := filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		rel, err := filepath.Rel(dir, path)
		if err != nil {
			return err
		}
		data, err := os.ReadFile(path) //nolint:gosec // a file under the cases folder being hashed
		if err != nil {
			return err
		}
		sum := sha256.Sum256(data)
		out = append(out, caseFile{filepath.ToSlash(rel), hex.EncodeToString(sum[:])})
		return nil
	})
	slices.SortFunc(out, func(a, b caseFile) int { return cmp.Compare(a.path, b.path) })
	return out, err
}

// firstFileDifference names the first file whose path or hash is not the
// one the table pins, or the first one missing from either side.
func firstFileDifference(got, want []caseFile) string {
	for i := range max(len(got), len(want)) {
		switch {
		case i >= len(got):
			return want[i].path + " is missing"
		case i >= len(want):
			return got[i].path + " is not in the table"
		case got[i].path != want[i].path:
			return fmt.Sprintf("file %d is %s, the table names %s", i+1, got[i].path, want[i].path)
		case got[i].sha256 != want[i].sha256:
			return fmt.Sprintf("%s has SHA-256 %s, the table pins %s", got[i].path, got[i].sha256, want[i].sha256)
		}
	}
	return ""
}

// The tripwire itself, on a copy of the cases: an edited, a removed and an
// added file each fail.
func TestCaseFilesTripwire(t *testing.T) {
	copyCases := func(t *testing.T) string {
		t.Helper()
		dir := t.TempDir()
		if err := os.CopyFS(dir, os.DirFS(casesDir)); err != nil {
			t.Fatal(err)
		}
		return dir
	}
	check := func(t *testing.T, dir, says string) {
		t.Helper()
		got, err := hashCaseFiles(dir)
		if err != nil {
			t.Fatal(err)
		}
		diff := firstFileDifference(got, caseFiles)
		if says == "" && diff != "" || !strings.Contains(diff, says) {
			t.Errorf("difference = %q, want it to contain %q", diff, says)
		}
	}
	t.Run("an unchanged copy", func(t *testing.T) { check(t, copyCases(t), "") })
	t.Run("an edited expected log", func(t *testing.T) {
		dir := copyCases(t)
		f := filepath.Join(dir, "happy", "expected.jsonl")
		if err := os.WriteFile(f, []byte("{}\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		check(t, dir, "happy/expected.jsonl has SHA-256 ")
	})
	t.Run("a removed file", func(t *testing.T) {
		dir := copyCases(t)
		if err := os.Remove(filepath.Join(dir, "usage-pause", "script.yaml")); err != nil {
			t.Fatal(err)
		}
		check(t, dir, "usage-pause/script.yaml is missing")
	})
	t.Run("an added file", func(t *testing.T) {
		dir := copyCases(t)
		if err := os.WriteFile(filepath.Join(dir, "usage-pause", "zz.md"), nil, 0o600); err != nil {
			t.Fatal(err)
		}
		check(t, dir, "usage-pause/zz.md is not in the table")
	})
	t.Run("a renamed file", func(t *testing.T) {
		dir := copyCases(t)
		if err := os.Rename(filepath.Join(dir, "happy", "briefs", "draft.md"), filepath.Join(dir, "happy", "briefs", "drafts.md")); err != nil {
			t.Fatal(err)
		}
		check(t, dir, "happy/briefs/drafts.md, the table names happy/briefs/draft.md")
	})
}
