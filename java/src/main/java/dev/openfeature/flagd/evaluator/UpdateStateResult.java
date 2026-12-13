package dev.openfeature.flagd.evaluator;

import java.util.Collections;
import java.util.List;

/**
 * Result of updating flag state: whether the configuration was accepted, the error message when
 * it was not, and the keys of the flags added, removed or changed.
 *
 * <p>Immutable. The flag-set metadata is read with {@link FlagEvaluator#getFlagSetMetadata()}.
 */
public final class UpdateStateResult {

    private final boolean success;
    private final String error;
    private final List<String> changedFlags;

    UpdateStateResult(boolean success, String error, List<String> changedFlags) {
        this.success = success;
        this.error = error;
        this.changedFlags = changedFlags == null || changedFlags.isEmpty()
                ? Collections.emptyList()
                : Collections.unmodifiableList(new java.util.ArrayList<>(changedFlags));
    }

    /**
     * Checks if the update was successful.
     *
     * @return true if successful, false if validation or parsing failed
     */
    public boolean isSuccess() {
        return success;
    }

    /**
     * Gets the error message if the update failed.
     *
     * @return the error message, or null if successful
     */
    public String getError() {
        return error;
    }

    /**
     * Gets the keys of the flags that were added, modified, or removed, sorted: relative to the
     * configuration that was serving (the last successful update), compared by a 64-bit hash of
     * each flag's definition. After a rejected update, the next one is compared with the
     * configuration that kept serving.
     *
     * @return an unmodifiable list, never null (empty when the update failed)
     */
    public List<String> getChangedFlags() {
        return changedFlags;
    }

    @Override
    public String toString() {
        return "UpdateStateResult{" +
                "success=" + success +
                (error != null ? ", error='" + error + '\'' : "") +
                ", changedFlags=" + changedFlags +
                '}';
    }
}
