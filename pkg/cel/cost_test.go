package cel_test

import (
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

// The results of the dex.* functions and of other functions that return a
// list must have a bounded size estimate. Otherwise any operation whose cost
// depends on the size of the result makes the expression look unbounded, and
// it is refused at compile time.
func TestCompileTimeCostOfFunctionResults(t *testing.T) {
	vars := append(dexcel.IdentityVariables(), dexcel.RequestVariables()...)
	compiler, err := dexcel.NewCompiler(vars)
	require.NoError(t, err)

	tests := map[string]string{
		"method on emailDomain":           `dex.emailDomain(identity.email).lowerAscii() in ['example.com']`,
		"method on emailLocalPart":        `dex.emailLocalPart(identity.email).lowerAscii() == 'admin'`,
		"exists over groupMatches":        `dex.groupMatches(identity.groups, 'team:*').exists(g, g == 'team:a')`,
		"method on a groupMatches item":   `dex.groupMatches(identity.groups, 'team:*').exists(g, g.lowerAscii() == 'team:a')`,
		"map over groupMatches":           `dex.groupMatches(identity.groups, 'team:*').map(g, g.lowerAscii()).exists(g, g == 'team:a')`,
		"in over groupFilter":             `'admin' in dex.groupFilter(identity.groups, ['admin', 'dev'])`,
		"method on a groupFilter item":    `dex.groupFilter(identity.groups, ['admin', 'dev']).all(g, g.upperAscii() == 'ADMIN')`,
		"method on a split item":          `identity.email.split('@')[1].lowerAscii() == 'example.com'`,
		"method on every split item":      `identity.email.split('@').exists(p, p.lowerAscii() == 'example.com')`,
		"emailDomain of a literal":        `dex.emailDomain('user@example.com').upperAscii() == 'EXAMPLE.COM'`,
		"emailDomain of a lowered email":  `dex.emailDomain(identity.email.lowerAscii()) in ['example.com']`,
		"size of groupMatches":            `size(dex.groupMatches(identity.groups, 'team:*')) > 0`,
		"concatenated groupMatches":       `(dex.groupMatches(identity.groups, 'team:*') + []).exists(g, g.lowerAscii() == 'team:a')`,
		"concatenated with a literal":     `(['admin'] + dex.groupMatches(identity.groups, 'team:*')).exists(g, g.lowerAscii() == 'team:a')`,
		"conditional groupMatches":        `(identity.email_verified ? dex.groupMatches(identity.groups, 'team:*') : []).exists(g, g.lowerAscii() == 'team:a')`,
		"index into a concatenation":      `(identity.email.split('@') + ['x'])[1].lowerAscii() == 'example.com'`,
		"function results in two clauses": `dex.emailDomain(identity.email).lowerAscii() == 'example.com' && dex.groupMatches(identity.groups, 'team:*').exists(g, g.lowerAscii() == 'team:a')`,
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

	// A bounded estimate must still add up: nested loops over a function
	// result exceed a small budget.
	strict, err := dexcel.NewCompiler(vars, dexcel.WithCostBudget(10_000))
	require.NoError(t, err)

	_, err = strict.CompileBool(`dex.groupMatches(identity.groups, 'team:*').exists(g1,
		dex.groupMatches(identity.groups, 'team:*').exists(g2, g1.lowerAscii() == g2.lowerAscii()))`)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "exceeds budget")
}

// The default bound for list items applies only to lists returned by
// functions. For a literal list the checker knows the size of every item, and
// that size must stay in the estimate.
func TestCompileTimeCostKeepsLiteralItemSizes(t *testing.T) {
	vars := append(dexcel.IdentityVariables(), dexcel.RequestVariables()...)
	long := strings.Repeat("a", 4*dexcel.DefaultStringMaxLength)

	tests := map[string]struct {
		budget  uint64
		expr    string
		wantErr bool
	}{
		"short literal item fits a small budget": {
			budget: 20,
			expr:   `['x'].exists(g, g.lowerAscii() == 'x')`,
		},
		"short literal item by index fits a small budget": {
			budget: 15,
			expr:   `['x'][0].lowerAscii() == 'x'`,
		},
		"long literal item is counted in full": {
			budget:  uint64(len(long)),
			expr:    `['` + long + `'].exists(g, g.lowerAscii() == 'x')`,
			wantErr: true,
		},
		"long literal passed through a function is counted in full": {
			budget:  uint64(len(long)),
			expr:    `dex.groupMatches(['` + long + `'], '*').exists(g, g.lowerAscii() == 'x')`,
			wantErr: true,
		},
		"long literal split by a function is counted in full": {
			budget:  uint64(len(long)),
			expr:    `'` + long + `'.split('@').exists(g, g.lowerAscii() == 'x')`,
			wantErr: true,
		},
		"literal list inside a loop over a function result": {
			budget: 3000,
			expr:   `dex.groupMatches(identity.groups, 'team:*').exists(g, ['x'].exists(g, g.lowerAscii() == 'x'))`,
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
				return
			}
			require.NoError(t, err)
		})
	}
}
