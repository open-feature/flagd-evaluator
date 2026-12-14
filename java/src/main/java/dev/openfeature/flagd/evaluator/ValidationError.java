package dev.openfeature.flagd.evaluator;

import java.util.Objects;

/**
 * One schema error of a flag configuration: the JSON pointer of the offending value (for example
 * {@code /flags/my-flag/state}; empty for the document itself) and the message.
 *
 * <p>Immutable.
 */
public final class ValidationError {

    private final String path;
    private final String message;

    ValidationError(String path, String message) {
        this.path = path;
        this.message = message;
    }

    /**
     * The JSON pointer of the offending value.
     *
     * @return the path, never null
     */
    public String path() {
        return path;
    }

    /**
     * What is wrong with the value.
     *
     * @return the message, never null
     */
    public String message() {
        return message;
    }

    @Override
    public boolean equals(Object o) {
        if (this == o) {
            return true;
        }
        if (!(o instanceof ValidationError)) {
            return false;
        }
        ValidationError that = (ValidationError) o;
        return path.equals(that.path) && message.equals(that.message);
    }

    @Override
    public int hashCode() {
        return Objects.hash(path, message);
    }

    @Override
    public String toString() {
        return (path.isEmpty() ? "/" : path) + ": " + message;
    }
}
