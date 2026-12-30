package tf

import "testing"

func TestAuditQueryCount(t *testing.T) {
	const start = `{"type":"list_start","list_start":{"address":"list.fake_thing.a","resource_type":"fake_thing"}}`
	const row = `{"type":"list_resource_found","list_resource_found":{"address":"list.fake_thing.a","resource_type":"fake_thing","identity":{"id":"x"}}}`
	const end = `{"type":"list_complete","list_complete":{"address":"list.fake_thing.a","resource_type":"fake_thing","total":1}}`
	for _, tc := range []struct {
		name, rows string
		ok         bool
	}{
		{"missing", "", false},
		{"complete", row, true},
		{"excess", row + "\n" + row, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			input := []byte(start + "\n" + tc.rows + "\n" + end + "\n")
			result, fatal, err := ParseQueryStream(input, "infra",
				func(string, string) ([]string, []string) { return []string{"id"}, nil },
				func(string) int { return 100 })
			ok := err == nil && len(fatal) == 0 && result != nil && len(result.Failed) == 0 && len(result.Unfinished) == 0 && len(result.Done) == 1
			if ok != tc.ok {
				t.Errorf("complete=%t want=%t result=%+v fatal=%v err=%v", ok, tc.ok, result, fatal, err)
			}
		})
	}
}
