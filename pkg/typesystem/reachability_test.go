package typesystem

import (
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/openfga/language/pkg/go/graph"

	"github.com/openfga/openfga/pkg/testutils"
	"github.com/openfga/openfga/pkg/tuple"
)

func pathExistsBySearch(t *TypeSystem, user, relation, objectType string) (bool, error) {
	userType, _, userRelation := tuple.ToUserParts(user)
	isUserset := userRelation != ""
	userTypeRelation := userType
	if isUserset {
		userTypeRelation = tuple.ToObjectRelationString(userType, userRelation)
	}

	toLabel := tuple.ToObjectRelationString(objectType, relation)
	normalPathExists, err := t.authorizationModelGraph.PathExists(userTypeRelation, toLabel)
	if err != nil {
		return false, err
	}
	if normalPathExists {
		return true, nil
	}
	if isUserset {
		return false, nil
	}

	wildcardPathExists, err := t.authorizationModelGraph.PathExists(tuple.TypedPublicWildcard(userType), toLabel)
	if err != nil {
		return false, nil
	}
	return wildcardPathExists, nil
}

var reachabilityTestModels = map[string]string{
	"wildcards_usersets_ttu": `
		model
			schema 1.1
		type user
		type bot
		type group
			relations
				define member: [user, user:*, group#member]
		type folder
			relations
				define owner: [user, bot]
				define parent: [folder]
				define viewer: [user, group#member] or owner or viewer from parent
		type document
			relations
				define parent: [folder]
				define writer: [user]
				define restricted: [bot]
				define viewer: [user:*] or writer or viewer from parent
	`,
	"intersection_exclusion": `
		model
			schema 1.1
		type user
		type employee
		type document
			relations
				define allowed: [user, employee]
				define blocked: [user]
				define writer: [user]
				define editor: writer and allowed
				define viewer: allowed but not blocked
	`,
	"conditions": `
		model
			schema 1.1
		type user
		type document
			relations
				define viewer: [user with in_hours, user:* with in_hours]
				define editor: [user]
		condition in_hours(hour: int) {
			hour >= 9 && hour < 17
		}
	`,
	"generated_large": generateReachabilityModel(40, 8),
}

func generateReachabilityModel(types, relations int) string {
	var b strings.Builder
	b.WriteString("model\n  schema 1.1\ntype user\ntype bot\n")
	for i := range types {
		fmt.Fprintf(&b, "type t%d\n  relations\n", i)
		fmt.Fprintf(&b, "    define bot_only: [bot]\n")
		if i > 0 {
			fmt.Fprintf(&b, "    define parent: [t%d]\n", i-1)
		}
		for j := range relations {
			switch {
			case j == 0:
				fmt.Fprintf(&b, "    define r0: [user, user:*]\n")
			case i == 0:
				fmt.Fprintf(&b, "    define r%d: [user] or r%d\n", j, j-1)
			default:
				fmt.Fprintf(&b, "    define r%d: [user, t%d#r0] or r%d or r%d from parent\n", j, i-1, j-1, j)
			}
		}
	}
	return b.String()
}

func newReachabilityTestTypesystem(t testing.TB, dsl string) *TypeSystem {
	t.Helper()
	typesys, err := NewAndValidate(t.Context(), testutils.MustTransformDSLToProtoWithID(dsl))
	require.NoError(t, err)
	return typesys
}

func TestReachIndexMatchesGraphSearch(t *testing.T) {
	for name, dsl := range reachabilityTestModels {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			typesys := newReachabilityTestTypesystem(t, dsl)

			type target struct{ objectType, relation string }
			users := []string{"unknown:x", "user:x#unknown", "unknown:x#member"}
			targets := []target{{"unknown", "viewer"}, {"user", "unknown"}, {"user", ""}}
			for typ := range typesys.typeDefinitions {
				users = append(users, typ+":x", typ+":*")
				for rel := range typesys.relations[typ] {
					users = append(users, typ+":x#"+rel)
					targets = append(targets, target{typ, rel})
				}
			}

			for _, user := range users {
				for _, tg := range targets {
					want, wantErr := pathExistsBySearch(typesys, user, tg.relation, tg.objectType)
					got, gotErr := typesys.PathExists(user, tg.relation, tg.objectType)

					msg := fmt.Sprintf("%s -> %s#%s", user, tg.objectType, tg.relation)
					require.Equal(t, want, got, msg)
					require.Equal(t, fmt.Sprint(wantErr), fmt.Sprint(gotErr), msg)
					require.Equal(t, errors.Is(wantErr, graph.ErrQueryingGraph), errors.Is(gotErr, graph.ErrQueryingGraph), msg)
				}
			}
		})
	}
}

func TestReachIndexConcurrentFirstUse(t *testing.T) {
	t.Run("goroutines filling the same rows at once all read the full row", func(t *testing.T) {
		typesys := newReachabilityTestTypesystem(t, reachabilityTestModels["generated_large"])

		var wg sync.WaitGroup
		for range 32 {
			wg.Go(func() {
				for i := range 40 {
					objectType := fmt.Sprintf("t%d", i)
					for _, rel := range []string{"r0", "r7", "bot_only"} {
						got, err := typesys.PathExists("user:x", rel, objectType)
						if assert.NoError(t, err) {
							assert.Equal(t, rel != "bot_only", got, "%s#%s", objectType, rel)
						}
					}
				}
			})
		}
		wg.Wait()
	})
}

func BenchmarkPathExists(b *testing.B) {
	typesys := newReachabilityTestTypesystem(b, reachabilityTestModels["generated_large"])

	cases := []struct {
		name, relation string
	}{
		{"reachable", "r7"},
		{"unreachable", "bot_only"},
	}
	for _, c := range cases {
		b.Run("index/"+c.name, func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				_, _ = typesys.PathExists("user:x", c.relation, "t39")
			}
		})
		b.Run("graph_search/"+c.name, func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				_, _ = pathExistsBySearch(typesys, "user:x", c.relation, "t39")
			}
		})
	}
}
