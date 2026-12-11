# Custom operators

Behavior of the [flagd custom operators](https://flagd.dev/reference/specifications/custom-operations/) as implemented in `src/operators/`. The README has the summary table.

## fractional

Consistent hashing for A/B testing. Same key always maps to the same bucket.

The bucketing input may be any non-null JSON value (string, number, boolean, object). It is
encoded as deterministic CBOR and hashed with MurmurHash3, so buckets match every flagd
implementation ([flagd#2011](https://github.com/open-feature/flagd/pull/2011)). Without an
explicit input, `[$flagd.flagKey, targetingKey]` is used; a missing, empty or non-string
`targetingKey` (or a `null` input) makes the operator return `null`, selecting the default variant.

Bucket names may be strings, booleans, numbers, `null` or JSON Logic; the selected name is the
operator's result, so `fractional` can also be a condition or feed another operator. A bucket's
weight defaults to 1; negative weights count as 0. Invalid buckets or weights, or weights that
sum to 0, make the operator return `null`.

```json
{"fractional": [{"var": "targetingKey"}, ["control", 50, "treatment", 50]]}
```

## sem_ver

Semantic version comparison with all standard operators plus caret (`^`) and tilde (`~`) ranges.

```json
{"sem_ver": [{"var": "app.version"}, ">=", "2.0.0"]}
```

Anything but three arguments, a value that is not a semantic version, or an unknown operator
makes the operator return `null`.

## starts_with / ends_with

Case-sensitive string prefix and suffix matching. Anything but two string arguments makes the
operator return `null`.

```json
{"starts_with": [{"var": "email"}, "admin@"]}
{"ends_with": [{"var": "filename"}, ".pdf"]}
```

## resolve

A terminal targeting result: a variant, and optionally a reason and metadata for the branch that
fired. Valid as the whole rule, as a result branch of `if` (single-clause `if` included), or as a
`fractional` bucket variant.

```json
{"if": [{"in": [{"var": "email"}, ["a@x.com"]]},
        {"resolve": ["on", "ALLOWLIST", [["details", "allowlisted"]]]},
        {"resolve": ["off", null, [["details", "everyone else"]]]}]}
```

- **Variant**: a string selects that variant; a boolean becomes `"true"`/`"false"`; a number is
  coerced like a plain result; `null` falls back like a plain `null` (default variant, `DEFAULT`).
  An empty or unknown variant is a `GENERAL` error.
- **Reason** (optional): replaces the reason the plain result would report. It is free-form and
  passed through as is; standard names such as `DISABLED` never change the outcome. `null` or
  `""` keeps the plain reason.
- **Metadata** (optional): `[key, value]` pairs (string key; string, boolean or finite number
  value), merged over the flag set and flag metadata. The last value of a duplicate key wins;
  the reserved keys `flagSetId` and `version` are skipped.

Every argument may be computed. A malformed call (not 1–3 arguments, an object, array or
non-finite variant, a non-string reason, malformed metadata) makes the operator return `null`,
selecting the default variant. Context data can't invoke or forge a `resolve` result.
