package clouddriver

import (
	"testing"

	"github.com/stretchr/testify/require"
)

// InRounds never puts a resource and one it references in the same call: one waits for what
// references it, and of resources that only wait for each other, as two security groups whose rules
// name each other, the first goes alone. A cycle is broken only inside it: a resource that one in a
// cycle references still waits for that one, and cycles nothing else references break side by side.
func TestInRoundsNeverPutsAResourceBesideOneItReferences(t *testing.T) {
	r := func(id string, refs ...string) Resource {
		out := Resource{ID: id}
		for _, ref := range refs {
			out.References = append(out.References, Reference{ID: ref})
		}
		return out
	}
	ids := func(rounds [][]Resource) [][]string {
		var out [][]string
		for _, round := range rounds {
			var ids []string
			for _, r := range round {
				ids = append(ids, r.ID)
			}
			out = append(out, ids)
		}
		return out
	}
	require.Equal(t, [][]string{{"child", "free"}, {"parent"}}, ids(InRounds([]Resource{r("parent"), r("child", "parent"), r("free", "free")})))
	require.Equal(t, [][]string{{"x"}, {"a"}, {"b"}, {"c"}}, ids(InRounds([]Resource{r("a", "b"), r("b", "c"), r("c", "a"), r("x", "a")})))
	require.Equal(t, [][]string{{"a"}, {"b"}}, ids(InRounds([]Resource{r("a", "b"), r("b", "a")})))
	require.Equal(t, [][]string{{"a"}, {"d", "b"}}, ids(InRounds([]Resource{r("d"), r("a", "d", "b"), r("b", "a")})))
	require.Equal(t, [][]string{{"a", "c"}, {"b", "d"}}, ids(InRounds([]Resource{r("a", "b"), r("b", "a"), r("c", "d"), r("d", "c")})))
}
