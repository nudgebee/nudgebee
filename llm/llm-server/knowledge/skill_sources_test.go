package knowledge

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestSyncTarget(t *testing.T) {
	c := func(s string) *string { return &s }
	cases := []struct {
		name, commit, want string
		src                SkillSource
		wantErr            bool
	}{
		{name: "auto sync takes the branch", src: SkillSource{AutoSync: true, Branch: "main", AvailableCommit: c("c2")}, want: "main"},
		{name: "first sync takes the branch", src: SkillSource{Branch: "main"}, want: "main"},
		{name: "the shown update", src: SkillSource{Branch: "main", LastCommit: c("c1"), AvailableCommit: c("c2")}, want: "c2"},
		{name: "no update: repair at the synced commit", src: SkillSource{Branch: "main", LastCommit: c("c1")}, want: "c1"},
		{name: "the commit the admin saw", src: SkillSource{LastCommit: c("c1"), AvailableCommit: c("c2")}, commit: "c2", want: "c2"},
		{name: "re-apply the synced commit", src: SkillSource{LastCommit: c("c1"), AvailableCommit: c("c2")}, commit: "c1", want: "c1"},
		{name: "a commit not shown", src: SkillSource{LastCommit: c("c1"), AvailableCommit: c("c3")}, commit: "c2", wantErr: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := syncTarget(tc.src, tc.commit)
			if tc.wantErr {
				assert.Error(t, err)
				return
			}
			assert.NoError(t, err)
			assert.Equal(t, tc.want, got)
		})
	}
}
