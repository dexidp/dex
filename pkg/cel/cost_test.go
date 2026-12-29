package cel_test

import (
	"math"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	dexcel "github.com/dexidp/dex/pkg/cel"
)

func TestEstimateCost(t *testing.T) {
	vars := dexcel.IdentityVariables()
	compiler, err := dexcel.NewCompiler(vars)
	require.NoError(t, err)

	tests := map[string]struct {
		expr string
	}{
		"simple bool": {
			expr: "true",
		},
		"string comparison": {
			expr: "identity.email == 'test@example.com'",
		},
		"group membership": {
			expr: "identity.groups.exists(g, g == 'admin')",
		},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			prog, err := compiler.Compile(tc.expr)
			require.NoError(t, err)

			est, err := compiler.EstimateCost(prog)
			require.NoError(t, err)
			assert.True(t, est.Max >= est.Min, "max cost should be >= min cost")
			assert.True(t, est.Max <= dexcel.DefaultCostBudget,
				"estimated max cost %d should be within default budget %d", est.Max, dexcel.DefaultCostBudget)
		})
	}
}

func TestCompileTimeCostAcceptsSimpleExpressions(t *testing.T) {
	vars := append(dexcel.IdentityVariables(), dexcel.RequestVariables()...)
	compiler, err := dexcel.NewCompiler(vars)
	require.NoError(t, err)

	tests := map[string]string{
		"literal":         "true",
		"email endsWith":  "identity.email.endsWith('@example.com')",
		"group check":     "'admin' in identity.groups",
		"emailDomain":     `dex.emailDomain(identity.email)`,
		"groupMatches":    `dex.groupMatches(identity.groups, "team:*")`,
		"groupFilter":     `dex.groupFilter(identity.groups, ["admin", "dev"])`,
		"combined policy": `identity.email.endsWith('@example.com') && 'admin' in identity.groups`,
		"complex policy": `identity.email.endsWith('@example.com') &&
			identity.groups.exists(g, g == 'admin') &&
			request.connector_id == 'okta' &&
			request.scopes.exists(s, s == 'openid')`,
		"filter+map chain": `identity.groups
			.filter(g, g.startsWith('team:'))
			.map(g, g.replace('team:', ''))
			.size() > 0`,
	}

	for name, expr := range tests {
		t.Run(name, func(t *testing.T) {
			_, err := compiler.Compile(expr)
			assert.NoError(t, err, "expression should compile within default budget")
		})
	}
}

func TestCompileTimeCostRejection(t *testing.T) {
	vars := append(dexcel.IdentityVariables(), dexcel.RequestVariables()...)

	tests := map[string]struct {
		budget uint64
		expr   string
	}{
		"simple exists exceeds tiny budget": {
			budget: 1,
			expr:   "identity.groups.exists(g, g == 'admin')",
		},
		"endsWith exceeds tiny budget": {
			budget: 2,
			expr:   "identity.email.endsWith('@example.com')",
		},
		"nested comprehension over groups exceeds moderate budget": {
			// Two nested iterations over groups: O(n^2) where n=100 → ~280K
			budget: 10_000,
			expr: `identity.groups.exists(g1,
				identity.groups.exists(g2,
					g1 != g2 && g1.startsWith(g2)
				)
			)`,
		},
		"cross-variable comprehension exceeds moderate budget": {
			// filter groups then check each against scopes: O(n*m) → ~162K
			budget: 10_000,
			expr: `identity.groups
				.filter(g, g.startsWith('team:'))
				.exists(g, request.scopes.exists(s, s == g))`,
		},
		"chained filter+map+filter+map exceeds small budget": {
			budget: 1000,
			expr: `identity.groups
				.filter(g, g.startsWith('team:'))
				.map(g, g.replace('team:', ''))
				.filter(g, g.size() > 3)
				.map(g, g.upperAscii())
				.size() > 0`,
		},
		"many independent exists exceeds small budget": {
			budget: 5000,
			expr: `identity.groups.exists(g, g.contains('a')) &&
				identity.groups.exists(g, g.contains('b')) &&
				identity.groups.exists(g, g.contains('c')) &&
				identity.groups.exists(g, g.contains('d')) &&
				identity.groups.exists(g, g.contains('e'))`,
		},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			compiler, err := dexcel.NewCompiler(vars, dexcel.WithCostBudget(tc.budget))
			require.NoError(t, err)

			_, err = compiler.Compile(tc.expr)
			assert.Error(t, err)
			assert.Contains(t, err.Error(), "estimated cost")
			assert.Contains(t, err.Error(), "exceeds budget")
		})
	}
}

// The results of the dex.* functions must have a bounded size estimate.
// Otherwise any operation whose cost depends on the size of the result makes
// the expression look unbounded, and it is refused at compile time.
func TestCompileTimeCostOfFunctionResults(t *testing.T) {
	vars := append(dexcel.IdentityVariables(), dexcel.RequestVariables()...)
	compiler, err := dexcel.NewCompiler(vars)
	require.NoError(t, err)

	tests := map[string]string{
		"method on emailDomain":          `dex.emailDomain(identity.email).lowerAscii() in ['example.com']`,
		"method on emailLocalPart":       `dex.emailLocalPart(identity.email).lowerAscii() == 'admin'`,
		"exists over groupMatches":       `dex.groupMatches(identity.groups, 'team:*').exists(g, g == 'team:a')`,
		"in over groupFilter":            `'admin' in dex.groupFilter(identity.groups, ['admin', 'dev'])`,
		"all over groupFilter":           `dex.groupFilter(identity.groups, ['admin', 'dev']).all(g, g.startsWith('a'))`,
		"emailDomain of a literal":       `dex.emailDomain('user@example.com').upperAscii() == 'EXAMPLE.COM'`,
		"emailDomain of a lowered email": `dex.emailDomain(identity.email.lowerAscii()) in ['example.com']`,
		"size of groupMatches":           `size(dex.groupMatches(identity.groups, 'team:*')) > 0`,
		"groupMatches of a literal list": `dex.groupMatches(['team:a', 'dev'], 'team:*').exists(g, g == 'team:a')`,
		"function results in two clauses": `dex.emailDomain(identity.email).lowerAscii() == 'example.com' &&
			dex.groupMatches(identity.groups, 'team:*').exists(g, g == 'team:a')`,
	}

	for name, expr := range tests {
		t.Run(name, func(t *testing.T) {
			prog, err := compiler.CompileBool(expr)
			require.NoError(t, err)

			est, err := compiler.EstimateCost(prog)
			require.NoError(t, err)
			assert.LessOrEqual(t, est.Max, dexcel.DefaultCostBudget)
		})
	}
}

// The size of a result comes from the size of the argument, so the estimate
// must grow with a long argument and stay unknown when the argument has no
// known size.
func TestCompileTimeCostOfFunctionResultsFollowsArgument(t *testing.T) {
	vars := append(dexcel.IdentityVariables(), dexcel.RequestVariables()...)
	long := strings.Repeat("a", 4*dexcel.DefaultStringMaxLength)

	tests := map[string]struct {
		budget  uint64
		expr    string
		wantErr bool
		// bounded: the refused estimate must be a real number, not the
		// unbounded maximum.
		bounded bool
	}{
		"short literal argument fits a small budget": {
			budget: 30,
			expr:   `dex.emailDomain('user@example.com').lowerAscii() == 'example.com'`,
		},
		"long literal argument is counted in full": {
			budget:  uint64(len(long)),
			expr:    `dex.emailLocalPart('` + long + `').lowerAscii() == 'x'`,
			wantErr: true,
		},
		"concatenated argument is counted in full": {
			budget:  uint64(2 * len(long)),
			expr:    `dex.emailLocalPart('` + long + `' + '` + long + `').lowerAscii() == 'x'`,
			wantErr: true,
		},
		"argument of unknown size stays unbounded": {
			budget:  dexcel.DefaultCostBudget,
			expr:    `dex.emailLocalPart('%s%s'.format([identity.email, identity.email])).lowerAscii() == 'x'`,
			wantErr: true,
		},
		"single loop over a result fits a moderate budget": {
			budget: 10_000,
			expr:   `dex.groupMatches(identity.groups, 'team:*').exists(g, g == 'team:a')`,
		},
		"nested loops over a result add up": {
			// The items are compared with literals, so every comparison is
			// bounded and only the two loops can exceed the budget.
			budget: 10_000,
			expr: `dex.groupMatches(identity.groups, 'team:*').exists(g1,
				dex.groupMatches(identity.groups, 'team:*').exists(g2, g1 == 'team:a' && g2 == 'team:b'))`,
			wantErr: true,
			bounded: true,
		},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			compiler, err := dexcel.NewCompiler(vars, dexcel.WithCostBudget(tc.budget))
			require.NoError(t, err)

			_, err = compiler.CompileBool(tc.expr)
			if tc.wantErr {
				require.Error(t, err)
				assert.Contains(t, err.Error(), "exceeds budget")
				if tc.bounded {
					assert.NotContains(t, err.Error(), strconv.FormatUint(math.MaxUint64, 10))
				}
				return
			}
			require.NoError(t, err)
		})
	}
}
