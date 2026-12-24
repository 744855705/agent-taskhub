package gitwt

import "testing"

func TestTaskBranchName(t *testing.T) {
	cases := []struct {
		integration string
		task        string
		want        string
	}{
		{integration: "taskhub/G001", task: "taskhub/G001/G001-T01", want: "taskhub/G001--G001-T01"},
		{integration: "taskhub/G001", task: "taskhub/G001/G001-T01/retry", want: "taskhub/G001--G001-T01--retry"},
		{integration: "taskhub/G001/", task: "taskhub/G001/G001-T01", want: "taskhub/G001--G001-T01"},
		{integration: "taskhub/G001", task: "taskhub/G001", want: "taskhub/G001--task"},
		{integration: "taskhub/G001", task: "taskhub-tasks/G001-T01", want: "taskhub-tasks/G001-T01"},
		{integration: "taskhub/G001", task: "taskhub/G001X/G001-T01", want: "taskhub/G001X/G001-T01"},
		{integration: "taskhub/G001", task: "taskhub/G002/G002-T01", want: "taskhub/G002/G002-T01"},
	}
	for _, tc := range cases {
		if got := taskBranchName(tc.integration, tc.task); got != tc.want {
			t.Errorf("taskBranchName(%q, %q) = %q, want %q", tc.integration, tc.task, got, tc.want)
		}
	}
}
