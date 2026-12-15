# Flag JSON schemas

`flags.json` and `targeting.json` are vendored copies of the flagd flag-definition schemas. The
evaluator embeds them with `include_str!` (`src/validation.rs`) and validates flag configurations
against them in strict mode, at the `flagdConfig` definition (flags as an object or an array), not
the document root (`providerConfig`, object only).

## Source

- Upstream: [open-feature/flagd-schemas](https://github.com/open-feature/flagd-schemas), directory `json/`.
- `$id`: `https://flagd.dev/schema/v0/flags.json` and `https://flagd.dev/schema/v0/targeting.json`.
- The `testbed` submodule does not vendor these schemas.

## Version

| File | Upstream state | Notes |
|------|----------------|-------|
| `flags.json` | upstream `main` at `f295aae` (upstream HEAD, 2026-12-10; 14 commits after the `json-schema-v0.2.15` tag, `1daf5ff`) | Identical to upstream `f295aae` and to `93e05b7`. |
| `targeting.json` | upstream `main` at `f295aae` plus the unmerged additions of [flagd-schemas PR #238](https://github.com/open-feature/flagd-schemas/pull/238), as in commit `93e05b7` ("Merge pull request #1 from toddbaert/feat/resolve-null-variant") | Keeps the resolve definitions (`resolveRule`, `terminalIfRule`, `terminalFractionalRule`) that #238 adds. Does not include upstream #239 (tightened targeting argument validation), which is on `main`. |

`targeting.json` therefore differs from upstream `main`. Keep these additions locally until #238
merges. After it merges, re-vendor `targeting.json` from `main` and drop the local-only parts.

## Local modifications

- `targeting.json` matches #238's head `93e05b7` in content, with four wording-only differences: two
  `$comment` strings about ajv strict mode, the description of a fractional bucket `variant`, and
  the description of boolean coercion in rule results. The local copy keeps the older wording.
- The resolve definitions come from the unmerged upstream PR #238 (commit `93e05b7`), added locally in #172 (b1ded22).
  They are not on upstream `main`.
- Because of the missing #239, strict mode accepts some targeting arguments that upstream HEAD
  rejects.
- `fractionalRule.fractional`, `terminalFractionalRule.fractional` and `terminalIfRule.if` choose
  between their two forms with `if`/`then`/`else` instead of `oneOf`/`anyOf` (flagd-evaluator
  #308). The forms are disjoint on a cheap test (whether the first item is an array; whether there
  is more than one argument), so the schemas accept the same documents. With `oneOf`/`anyOf`, boon
  validated the nested rule once per form at every level (it keeps validating array items after a
  form has failed), which made nested `fractional`, and nested `if`s ending in `resolve`, take
  exponential time and memory to validate. Keep this change when re-vendoring until upstream
  adopts it; `validation::tests::nested_branching_rules_validate_in_polynomial_time` fails without
  it.
- `unaryOp` (the operand of `!` and `!!`) chooses between its two forms with `if`/`then`/`else`
  instead of `anyOf` (flagd-evaluator #316): a one-item array is the shorthand and its item is
  checked as `args`; anything else is `args`. With the `anyOf`, a one-item array whose item was
  invalid fell through to the second branch, which took the whole array as a literal, so strict
  mode accepted `{"!":[{"bogus":1}]}`. This changes the verdict: those rules are now rejected, as
  `{"!":{"bogus":1}}` always was (`{"!":[{}]}` too). Keep this change when
  re-vendoring until upstream adopts it (upstream flagd-schemas issue: to be filed);
  `validation::tests::dispatch_keeps_the_results` and the differential test cover it.
- `primitive`'s `array` type, the `in` haystack's array and the default of `var` (the items after
  the first) check their items as `args` (flagd-evaluator #353, #316): a literal array is looked
  into, as the evaluator evaluates every item of one (datalogic compiles each item as a rule or a
  value), so `{"cat":[[{"bogus":1}]]}`, `{"!":[true,{"bogus":1}]}` and `{"var":["x",{"bogus":1}]}`
  are rejected like `{"cat":[{"bogus":1}]}`. Upstream's bare `array` accepts anything inside.
  Validation stays linear (no branching: `args` already picks by type), but a big literal array now
  costs validation time per item (about 1 ms per 1k items, ~100 ms for 100k, e.g. a large `in`
  allow-list in every flag). An array directly inside an array counts as a level at
  `MAX_RULE_DEPTH` (an operator's own argument array does not), data arrays included: a literal
  array level costs ~12 KiB of native stack, an object ~33 KiB. The other array shorthands were
  audited: `missing`, `missing_some`, the binary, variadic, unary and `fractional` forms already
  check their items. Keep this change when re-vendoring until upstream adopts it.

## Updating

1. Pick the upstream commit to vendor. Use `main` for `flags.json`. For `targeting.json`, use
   `main` unless #238 has merged or you need its additions. Check the state with
   `gh api repos/open-feature/flagd-schemas/pulls/238 --jq .state` and
   `gh api repos/open-feature/flagd-schemas/commits?path=json/targeting.json`.
2. Fetch both files at that commit:
   ```bash
   dir=$(mktemp -d)
   gh api "repos/open-feature/flagd-schemas/contents/json/flags.json?ref=<sha>" --jq .content | base64 -d > "$dir/flags.json"
   gh api "repos/open-feature/flagd-schemas/contents/json/targeting.json?ref=<sha>" --jq .content | base64 -d > "$dir/targeting.json"
   ```
3. Compare the normalised copies to check what changed:
   ```bash
   diff <(jq -S . "$dir/flags.json") <(jq -S . schemas/flags.json)
   diff <(jq -S . "$dir/targeting.json") <(jq -S . schemas/targeting.json)
   ```
4. Copy the files into `schemas/`, then run `cargo test`. The validation, Gherkin and golden-result
   suites exercise the schemas. If evaluation results change, regenerate the golden results with
   `UPDATE_GOLDEN=1 cargo test --test golden_results_tests`.
5. Update the table above.

Renovate does not track these files, so the update is manual.
