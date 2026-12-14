"""Type stubs for the flagd_evaluator module (PyO3 bindings, see src/lib.rs)."""

from collections.abc import Callable
from typing import Any, Literal, TypedDict, final, type_check_only

from typing_extensions import NotRequired

__all__ = ["FlagEvaluator", "evaluate_targeting"]

@type_check_only
class EvaluationResult(TypedDict):
    """Result of a flag evaluation.

    Errors are reported in-band: `reason` is "ERROR" and `errorCode` is set.
    Keys marked NotRequired are absent when unset.
    """

    value: Any
    reason: str
    variant: NotRequired[str]
    errorCode: NotRequired[str]
    errorMessage: NotRequired[str]
    flagMetadata: NotRequired[dict[str, Any]]

@type_check_only
class EvaluationDetails(TypedDict):
    """Result of the typed methods (`evaluate_boolean` ... `evaluate_object`).

    All six keys are always present. `value` is the caller's default, as
    given, on an error and when the flag has no value (disabled, or no
    default variant, including targeting that returned null without one).
    A value of another type than requested is an ERROR/TYPE_MISMATCH result
    that keeps the flag's metadata.
    """

    value: Any
    variant: str | None
    reason: str
    errorCode: str | None
    errorMessage: str | None
    flagMetadata: dict[str, Any]

@type_check_only
class UpdateStateResult(TypedDict):
    """Result of `FlagEvaluator.update_state()`.

    A rejected configuration is reported here, not raised: `success` is False,
    `error` holds the message and `changedFlags` is empty. The flag-set
    metadata is read with `get_flag_set_metadata()`.
    """

    success: bool
    error: str | None
    changedFlags: list[str]

@type_check_only
class ValidationWarning(TypedDict):
    """One schema error of a Permissive-mode configuration (see `on_validation_warnings`)."""

    path: str
    message: str

@type_check_only
class TargetingResult(TypedDict):
    """Result of `evaluate_targeting()`. `error` is present only when `success` is False."""

    success: bool
    result: Any
    error: NotRequired[str]

@final
class FlagEvaluator:
    """
    Stateful feature flag evaluator.

    This class maintains an internal state of feature flag configurations
    and provides methods to evaluate flags against context data.

    Example:
        >>> evaluator = FlagEvaluator()
        >>> evaluator.update_state(
        ...     '{"flags": {"myFlag": {"state": "ENABLED",'
        ...     ' "variants": {"on": true, "off": false}, "defaultVariant": "on"}}}'
        ... )
        >>> evaluator.evaluate_boolean("myFlag", {}, False)["value"]
        True
    """

    def __new__(
        cls,
        permissive: bool = False,
        *,
        validation_mode: Literal["strict", "permissive", "off"] | None = None,
        on_validation_warnings: Callable[[list[ValidationWarning]], object] | None = None,
    ) -> FlagEvaluator:
        """
        Create a new FlagEvaluator instance.

        Args:
            permissive: An alias for `validation_mode="permissive"`.
            validation_mode: "strict" (the default) validates against the
                flagd schema and rejects invalid configurations. "permissive"
                loads without the schema and validates in the background
                after each successful update_state(). "off" does not validate
                against the schema (for configurations validated upstream).
            on_validation_warnings: Permissive only: called from a background
                thread with the schema errors (`path`, `message`) of the latest
                successful update, if it is invalid and still the latest when
                validated; an update identical to the previous one is not
                validated again. Defaults to a warning on the "flagd_evaluator"
                logger; a handler that raises is logged.

        Raises:
            ValueError: An unknown mode, or permissive=True with another mode
            TypeError: on_validation_warnings is not callable
        """
        ...

    def update_state(self, config: str) -> UpdateStateResult:
        """
        Update the flag configuration state.

        Args:
            config: Flag configuration as a JSON or YAML string. A string
                starting with `{` is read as JSON, anything else as YAML.

        Returns:
            `success`, `error` (None on success) and `changedFlags`. An invalid
            configuration, including YAML that does not parse, does not raise:
            `success` is False, `error` holds the message and the current
            configuration keeps serving, so check `success`.

        Raises:
            RuntimeError: After close()
        """
        ...

    def evaluate(self, flag_key: str, context: dict[str, Any]) -> EvaluationResult:
        """
        Evaluate a feature flag.

        Evaluation errors (for example an unknown flag) do not raise: they are
        reported in the result's `reason`, `errorCode` and `errorMessage`.
        This includes a context value that isn't JSON (INVALID_CONTEXT): a
        container other than dict/list/tuple, a non-str key, NaN or
        Infinity, an int outside [-2^63, 2^64), or nesting over 128 levels
        (counting the context itself). Only referenced keys are converted
        when the flag's required keys are known. Raises RuntimeError after
        close().

        Args:
            flag_key: The flag key to evaluate
            context: Evaluation context

        Returns:
            Evaluation result with value, variant, reason, and metadata
        """
        ...

    def evaluate_all(self, context: dict[str, Any]) -> dict[str, EvaluationResult]:
        """
        Evaluate every flag of the current configuration against one context
        (OFREP bulk, ResolveAll).

        Each result is the one `evaluate` gives for that flag and context,
        disabled flags included (reason DISABLED). Static and disabled flags
        are answered on the host; the others are evaluated with one call into
        the core, the context converted and parsed once. When the full context
        cannot be used as a whole (for example a bad value under a key no rule
        reads), each flag is evaluated on its own with its filtered context.

        Returns:
            The result of every flag by flag key (the dicts are the caller's);
            empty before the first successful update_state(). Raises
            RuntimeError after close().
        """
        ...

    def evaluate_boolean(
        self, flag_key: str, context: dict[str, Any], default_value: bool
    ) -> EvaluationDetails:
        """
        Evaluate a boolean flag.

        Args:
            flag_key: The flag key to evaluate
            context: Evaluation context
            default_value: The value on an error or when there is no value

        Returns:
            The details; a non-boolean value is TYPE_MISMATCH
        """
        ...

    def evaluate_string(
        self, flag_key: str, context: dict[str, Any], default_value: str
    ) -> EvaluationDetails:
        """Evaluate a string flag; a non-string value is TYPE_MISMATCH (no conversion)."""
        ...

    def evaluate_integer(
        self, flag_key: str, context: dict[str, Any], default_value: int
    ) -> EvaluationDetails:
        """
        Evaluate an integer flag.

        A number with an integral value in the i64 range is accepted (2.0 is
        2); 1.5, out-of-range values and booleans are TYPE_MISMATCH.
        """
        ...

    def evaluate_float(
        self, flag_key: str, context: dict[str, Any], default_value: float
    ) -> EvaluationDetails:
        """Evaluate a float flag; any number is accepted and returned as a float."""
        ...

    def evaluate_object(
        self, flag_key: str, context: dict[str, Any], default_value: dict[str, Any]
    ) -> EvaluationDetails:
        """Evaluate an object flag; only a JSON object is accepted (arrays are TYPE_MISMATCH)."""
        ...

    def close(self) -> None:
        """
        Release the configuration and the caches. Afterwards every evaluation,
        update_state() and get_flag_set_metadata() raise RuntimeError.
        Closing again releases nothing more but also waits for the background
        worker. A pending background validation is dropped,
        one in flight is waited for (by every close() call); no warnings are
        reported after close.
        """
        ...

    def get_flag_set_metadata(self) -> dict[str, Any]:
        """
        Get the flag-set metadata of the current configuration.

        Returns:
            A copy of the flag-set metadata without `$`-prefixed keys: empty
            before the first successful update_state(), and replaced only by a
            successful one.
        """
        ...

def evaluate_targeting(
    targeting: dict[str, Any], context: dict[str, Any]
) -> TargetingResult:
    """
    Evaluate targeting rules (JSON Logic) against context data.

    A helper for the flagd provider; for flag evaluation use `FlagEvaluator`.
    Evaluation errors do not raise: `success` is False and `error` holds the message.

    Args:
        targeting: JSON Logic targeting rules
        context: Evaluation context data

    Returns:
        Result with `success`, `result` and, on failure, `error`
    """
    ...
