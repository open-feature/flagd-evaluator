package dev.openfeature.flagd.evaluator;

import java.util.Collections;
import java.util.List;

/**
 * The schema errors the background validation of {@link FlagEvaluator.ValidationMode#PERMISSIVE}
 * found in a configuration that was loaded anyway. Passed to the handler set with
 * {@link FlagEvaluator.Builder#validationWarningHandler(java.util.function.Consumer)}.
 *
 * <p>Immutable.
 */
public final class ValidationWarnings {

    private final List<ValidationError> errors;

    ValidationWarnings(List<ValidationError> errors) {
        this.errors = Collections.unmodifiableList(new java.util.ArrayList<>(errors));
    }

    /**
     * The schema errors, in the order the validator reported them.
     *
     * @return an unmodifiable list, never empty
     */
    public List<ValidationError> errors() {
        return errors;
    }

    @Override
    public String toString() {
        return "ValidationWarnings" + errors;
    }
}
