# Flag JSON schemas

`flags.json` and `targeting.json` are vendored copies of the flagd flag-definition schemas. The
evaluator embeds them with `include_str!` (`src/validation.rs`) and validates flag configurations
against them in strict mode.

## Source

- Upstream: [open-feature/flagd-schemas](https://github.com/open-feature/flagd-schemas), directory `json/`.
- `$id`: `https://flagd.dev/schema/v0/flags.json` and `https://flagd.dev/schema/v0/targeting.json`.
- The `testbed` submodule does not vendor these schemas.

## Version

| File | Upstream commit | Notes |
|------|-----------------|-------|
| `flags.json` | `f295aae` (json-schema v0.2.15, 2026-12-10) | Identical to upstream `f295aae`, and to upstream `93e05b7`. |
| `targeting.json` | `93e05b7` (2026-11-27, flagd-schemas #238, resolve operator) | Does not include upstream `f295aae` (#239, tightened targeting argument validation). |

## Local modifications

- `targeting.json` matches upstream `93e05b7` in content, with four wording-only differences: two
  `$comment` strings about ajv strict mode, the description of a fractional bucket `variant`, and
  the description of boolean coercion in rule results. The local copy keeps the older wording.
- The resolve definitions come from upstream #238, added in #172 (b1ded22).
- Because of the missing #239, strict mode accepts some targeting arguments that upstream HEAD
  rejects.

## Updating

1. Pick the upstream commit to vendor. Check the release state with
   `gh api repos/open-feature/flagd-schemas/commits?path=json/flags.json`.
2. Fetch both files at that commit:
   ```bash
   gh api "repos/open-feature/flagd-schemas/contents/json/flags.json?ref=<sha>" --jq .content | base64 -d > /tmp/flags.json
   gh api "repos/open-feature/flagd-schemas/contents/json/targeting.json?ref=<sha>" --jq .content | base64 -d > /tmp/targeting.json
   ```
   Use a scratch directory, not `/tmp`, if you prefer.
3. Compare the normalised copies to check what changed: `diff <(jq -S . /tmp/targeting.json) <(jq -S . schemas/targeting.json)`.
4. Copy the files into `schemas/`, then run `cargo test`. The validation, Gherkin and golden-result
   suites exercise the schemas. If evaluation results change, regenerate the golden results with
   `UPDATE_GOLDEN=1 cargo test --test golden_results_tests`.
5. Update the table above and this README's history.

Renovate does not track these files, so the update is manual.
