"""Type stubs for the flagd_evaluator module (PyO3 bindings, see src/lib.rs)."""

from typing import Any, TypedDict, final, type_check_only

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
class UpdateStateResponse(TypedDict):
    """Response of `FlagEvaluator.update_state()`.

    A rejected configuration is reported here, not raised: `success` is False
    and `error` holds the message.
    """

    success: bool
    error: NotRequired[str]
    changedFlags: NotRequired[list[str]]
    preEvaluated: NotRequired[dict[str, EvaluationResult]]
    requiredContextKeys: NotRequired[dict[str, list[str]]]
    flagIndices: NotRequired[dict[str, int]]
    flagSetMetadata: NotRequired[dict[str, Any]]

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
        >>> evaluator.evaluate_bool("myFlag", {}, False)
        True
    """

    def __new__(cls, permissive: bool = False) -> FlagEvaluator:
        """
        Create a new FlagEvaluator instance.

        Args:
            permissive: If True, accept invalid configurations (permissive
                validation). If False (the default), reject them (strict).
        """
        ...

    def update_state(self, config: str) -> UpdateStateResponse:
        """
        Update the flag configuration state.

        Args:
            config: Flag configuration as a JSON or YAML string. A string
                starting with `{` is read as JSON, anything else as YAML.

        Returns:
            Update response with the changed flag keys, pre-evaluated results,
            required context keys and flag indices. An invalid configuration
            does not raise: `success` is False and `error` holds the message,
            so check `success`.

        Raises:
            ValueError: If the YAML cannot be parsed
        """
        ...

    def evaluate(self, flag_key: str, context: dict[str, Any]) -> EvaluationResult:
        """
        Evaluate a feature flag.

        Evaluation errors (for example an unknown flag) do not raise: they are
        reported in the result's `reason`, `errorCode` and `errorMessage`.
        A context value that cannot be converted to JSON raises; this also
        holds for the typed `evaluate_*` methods.

        Args:
            flag_key: The flag key to evaluate
            context: Evaluation context

        Returns:
            Evaluation result with value, variant, reason, and metadata
        """
        ...

    def evaluate_bool(
        self, flag_key: str, context: dict[str, Any], default_value: bool
    ) -> bool:
        """
        Evaluate a boolean flag.

        Args:
            flag_key: The flag key to evaluate
            context: Evaluation context
            default_value: Returned if evaluation fails or the value is not a boolean

        Returns:
            The evaluated boolean value
        """
        ...

    def evaluate_string(
        self, flag_key: str, context: dict[str, Any], default_value: str
    ) -> str:
        """
        Evaluate a string flag.

        Args:
            flag_key: The flag key to evaluate
            context: Evaluation context
            default_value: Returned if evaluation fails or the value is not a string

        Returns:
            The evaluated string value
        """
        ...

    def evaluate_int(
        self, flag_key: str, context: dict[str, Any], default_value: int
    ) -> int:
        """
        Evaluate an integer flag.

        Args:
            flag_key: The flag key to evaluate
            context: Evaluation context
            default_value: Returned if evaluation fails or the value is not an integer

        Returns:
            The evaluated integer value
        """
        ...

    def evaluate_float(
        self, flag_key: str, context: dict[str, Any], default_value: float
    ) -> float:
        """
        Evaluate a float flag.

        Args:
            flag_key: The flag key to evaluate
            context: Evaluation context
            default_value: Returned if evaluation fails or the value is not a number

        Returns:
            The evaluated float value
        """
        ...

    def get_flag_set_metadata(self) -> dict[str, Any]:
        """
        Get the flag-set level metadata from the most recent update_state() call.

        Returns:
            Dict containing flag-set metadata, or empty dict if not present.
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
