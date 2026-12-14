package dev.openfeature.flagd.evaluator;

import static org.assertj.core.api.Assertions.assertThat;

import dev.openfeature.sdk.MutableContext;
import java.time.Duration;
import java.util.List;
import java.util.concurrent.CopyOnWriteArrayList;
import java.util.concurrent.CountDownLatch;
import java.util.concurrent.TimeUnit;
import java.util.concurrent.atomic.AtomicBoolean;
import java.util.concurrent.atomic.AtomicInteger;
import org.junit.jupiter.api.Test;
import org.junit.jupiter.params.ParameterizedTest;
import org.junit.jupiter.params.provider.CsvSource;

/**
 * The validation modes (#341): STRICT validates during the load, PERMISSIVE loads at once and
 * validates in the background, OFF does not validate against the schema.
 */
class ValidationModeTest {

    /** Invalid by the schema only: an unknown state. */
    private static final String BROKEN = "{\"flags\":{\"broken\":{\"state\":\"BROKEN\","
            + "\"variants\":{\"a\":true},\"defaultVariant\":\"a\"}}}";
    private static final String VALID = "{\"flags\":{\"ok\":{\"state\":\"ENABLED\","
            + "\"variants\":{\"a\":true},\"defaultVariant\":\"a\"}}}";
    private static final Duration WAIT = Duration.ofSeconds(30);

    private static FlagEvaluator evaluator(FlagEvaluator.ValidationMode mode, boolean compileCache,
                                           List<ValidationWarnings> warnings) {
        return FlagEvaluator.builder()
                .validationMode(mode)
                .compileCache(compileCache)
                .validationWarningHandler(warnings::add)
                .build();
    }

    @ParameterizedTest(name = "compileCache={0}")
    @CsvSource({"false", "true"})
    void permissiveLoadsAtOnceAndReportsSchemaErrorsLater(boolean compileCache) throws Exception {
        List<ValidationWarnings> warnings = new CopyOnWriteArrayList<>();
        try (FlagEvaluator evaluator = evaluator(FlagEvaluator.ValidationMode.PERMISSIVE, compileCache, warnings)) {
            assertThat(evaluator.updateState(BROKEN).isSuccess()).isTrue();
            assertThat(evaluator.evaluateFlag(Boolean.class, "broken", new MutableContext()).getValue()).isTrue();

            assertThat(evaluator.awaitValidation(WAIT)).isTrue();
            assertThat(warnings).hasSize(1);
            assertThat(warnings.get(0).errors()).isNotEmpty()
                    .anySatisfy(e -> assertThat(e.path()).startsWith("/flags"));

            // A valid update reports nothing.
            assertThat(evaluator.updateState(VALID).isSuccess()).isTrue();
            assertThat(evaluator.awaitValidation(WAIT)).isTrue();
            assertThat(warnings).hasSize(1);
        }
    }

    @ParameterizedTest(name = "compileCache={0}")
    @CsvSource({"false", "true"})
    void aLaterSuccessfulUpdateSupersedesTheValidation(boolean compileCache) throws Exception {
        List<ValidationWarnings> warnings = new CopyOnWriteArrayList<>();
        try (FlagEvaluator evaluator = evaluator(FlagEvaluator.ValidationMode.PERMISSIVE, compileCache, warnings)) {
            // Held, so the invalid update is still pending when the valid one replaces it.
            evaluator.withValidationHeld(() -> {
                assertThat(evaluator.updateState(BROKEN).isSuccess()).isTrue();
                assertThat(evaluator.updateState(VALID).isSuccess()).isTrue();
            });
            assertThat(evaluator.awaitValidation(WAIT)).isTrue();
            assertThat(warnings).isEmpty();
        }
    }

    @Test
    void aValidationInFlightIsNotReportedAfterALaterUpdate() throws Exception {
        CountDownLatch inHandler = new CountDownLatch(1);
        CountDownLatch release = new CountDownLatch(1);
        List<ValidationWarnings> warnings = new CopyOnWriteArrayList<>();
        try (FlagEvaluator evaluator = FlagEvaluator.builder()
                .validationMode(FlagEvaluator.ValidationMode.PERMISSIVE)
                .validationWarningHandler(w -> {
                    warnings.add(w);
                    inHandler.countDown();
                    try {
                        release.await();
                    } catch (InterruptedException e) {
                        Thread.currentThread().interrupt();
                    }
                })
                .build()) {
            // The first invalid update is reported; while its handler runs, a second invalid
            // update is pending and a valid one supersedes it.
            assertThat(evaluator.updateState(BROKEN).isSuccess()).isTrue();
            assertThat(inHandler.await(30, TimeUnit.SECONDS)).isTrue();
            assertThat(evaluator.updateState(BROKEN.replace("broken", "other")).isSuccess()).isTrue();
            assertThat(evaluator.updateState(VALID).isSuccess()).isTrue();
            release.countDown();
            assertThat(evaluator.awaitValidation(WAIT)).isTrue();
            assertThat(warnings).hasSize(1);
        }
    }

    @Test
    void aRejectedUpdateDoesNotSupersedeTheValidation() throws Exception {
        List<ValidationWarnings> warnings = new CopyOnWriteArrayList<>();
        try (FlagEvaluator evaluator = evaluator(FlagEvaluator.ValidationMode.PERMISSIVE, true, warnings)) {
            assertThat(evaluator.updateState(BROKEN).isSuccess()).isTrue();
            assertThat(evaluator.updateState("{not json").isSuccess()).isFalse();
            assertThat(evaluator.awaitValidation(WAIT)).isTrue();
            assertThat(warnings).hasSize(1);
        }
    }

    @Test
    void aRunningValidationIsNotReportedAfterALaterUpdate() throws Exception {
        CountDownLatch validating = new CountDownLatch(1);
        CountDownLatch release = new CountDownLatch(1);
        List<ValidationWarnings> warnings = new CopyOnWriteArrayList<>();
        try (FlagEvaluator evaluator = evaluator(FlagEvaluator.ValidationMode.PERMISSIVE, true, warnings)) {
            evaluator.beforeValidate(() -> {
                validating.countDown();
                awaitQuietly(release);
            });
            // The invalid update's validation is running (the worker took it) when the valid one
            // succeeds.
            assertThat(evaluator.updateState(BROKEN).isSuccess()).isTrue();
            assertThat(validating.await(30, TimeUnit.SECONDS)).isTrue();
            assertThat(evaluator.updateState(VALID).isSuccess()).isTrue();
            release.countDown();
            assertThat(evaluator.awaitValidation(WAIT)).isTrue();
            assertThat(warnings).isEmpty();
        }
    }

    @Test
    void anIdenticalConfigurationIsNotValidatedAgain() throws Exception {
        List<ValidationWarnings> warnings = new CopyOnWriteArrayList<>();
        AtomicInteger validations = new AtomicInteger();
        try (FlagEvaluator evaluator = evaluator(FlagEvaluator.ValidationMode.PERMISSIVE, true, warnings)) {
            evaluator.beforeValidate(validations::incrementAndGet);
            assertThat(evaluator.updateState(BROKEN).isSuccess()).isTrue();
            assertThat(evaluator.awaitValidation(WAIT)).isTrue();
            assertThat(evaluator.updateState(BROKEN).isSuccess()).isTrue();
            assertThat(evaluator.awaitValidation(WAIT)).isTrue();
            assertThat(warnings).hasSize(1);
            assertThat(validations).hasValue(1);

            // A change and back: each change is validated and reported.
            assertThat(evaluator.updateState(VALID).isSuccess()).isTrue();
            assertThat(evaluator.awaitValidation(WAIT)).isTrue();
            assertThat(evaluator.updateState(BROKEN).isSuccess()).isTrue();
            assertThat(evaluator.awaitValidation(WAIT)).isTrue();
            assertThat(warnings).hasSize(2);
            assertThat(validations).hasValue(3);
        }
    }

    @Test
    void anIdenticalUpdateDoesNotSupersedeTheRunningValidation() throws Exception {
        CountDownLatch validating = new CountDownLatch(1);
        CountDownLatch release = new CountDownLatch(1);
        List<ValidationWarnings> warnings = new CopyOnWriteArrayList<>();
        try (FlagEvaluator evaluator = evaluator(FlagEvaluator.ValidationMode.PERMISSIVE, true, warnings)) {
            evaluator.beforeValidate(() -> {
                validating.countDown();
                awaitQuietly(release);
            });
            assertThat(evaluator.updateState(BROKEN).isSuccess()).isTrue();
            assertThat(validating.await(30, TimeUnit.SECONDS)).isTrue();
            assertThat(evaluator.updateState(BROKEN).isSuccess()).isTrue();
            release.countDown();
            assertThat(evaluator.awaitValidation(WAIT)).isTrue();
            assertThat(warnings).hasSize(1);
        }
    }

    @Test
    void onlyPermissiveNeedsValidateFlags() {
        assertThat(FlagEvaluator.modeExports(FlagEvaluator.ValidationMode.STRICT)).doesNotContain("validate_flags");
        assertThat(FlagEvaluator.modeExports(FlagEvaluator.ValidationMode.OFF)).doesNotContain("validate_flags");
        assertThat(FlagEvaluator.modeExports(FlagEvaluator.ValidationMode.PERMISSIVE)).contains("validate_flags");
    }

    @Test
    void closeWaitsForTheRunningValidationAndNoHandlerCallFollows() throws Exception {
        CountDownLatch validating = new CountDownLatch(1);
        CountDownLatch release = new CountDownLatch(1);
        AtomicInteger calls = new AtomicInteger();
        FlagEvaluator evaluator = FlagEvaluator.builder()
                .validationMode(FlagEvaluator.ValidationMode.PERMISSIVE)
                .validationWarningHandler(w -> calls.incrementAndGet())
                .build();
        evaluator.beforeValidate(() -> {
            validating.countDown();
            awaitQuietly(release);
        });
        assertThat(evaluator.updateState(BROKEN).isSuccess()).isTrue();
        assertThat(validating.await(30, TimeUnit.SECONDS)).isTrue();

        AtomicBoolean released = new AtomicBoolean();
        AtomicBoolean closedBeforeRelease = new AtomicBoolean();
        CountDownLatch closeReturned = new CountDownLatch(1);
        Thread closer = new Thread(() -> {
            evaluator.close();
            closedBeforeRelease.set(!released.get());
            closeReturned.countDown();
        });
        closer.start();
        // close() is blocked on the held validation.
        assertThat(closeReturned.await(200, TimeUnit.MILLISECONDS)).isFalse();
        released.set(true);
        release.countDown();
        assertThat(closeReturned.await(30, TimeUnit.SECONDS)).isTrue();
        closer.join();
        assertThat(closedBeforeRelease).isFalse();
        // close() joined the worker: nothing is pending or running, and the validation that
        // finished after close started did not report.
        assertThat(evaluator.awaitValidation(Duration.ZERO)).isTrue();
        assertThat(calls).hasValue(0);
    }

    private static void awaitQuietly(CountDownLatch latch) {
        try {
            latch.await();
        } catch (InterruptedException e) {
            Thread.currentThread().interrupt();
        }
    }

    @Test
    void aThrowingHandlerDoesNotStopTheWorker() throws Exception {
        AtomicInteger calls = new AtomicInteger();
        try (FlagEvaluator evaluator = FlagEvaluator.builder()
                .validationMode(FlagEvaluator.ValidationMode.PERMISSIVE)
                .validationWarningHandler(w -> {
                    calls.incrementAndGet();
                    throw new IllegalStateException("handler failure (expected by the test)");
                })
                .build()) {
            assertThat(evaluator.updateState(BROKEN).isSuccess()).isTrue();
            assertThat(evaluator.awaitValidation(WAIT)).isTrue();
            assertThat(evaluator.updateState(BROKEN.replace("broken", "other")).isSuccess()).isTrue();
            assertThat(evaluator.awaitValidation(WAIT)).isTrue();
            assertThat(calls).hasValue(2);
        }
    }

    @ParameterizedTest(name = "compileCache={0}")
    @CsvSource({"false", "true"})
    void offLoadsWithoutValidationAndTreatsAnUnknownStateAsEnabled(boolean compileCache) throws Exception {
        List<ValidationWarnings> warnings = new CopyOnWriteArrayList<>();
        try (FlagEvaluator evaluator = evaluator(FlagEvaluator.ValidationMode.OFF, compileCache, warnings)) {
            assertThat(evaluator.updateState(BROKEN).isSuccess()).isTrue();
            EvaluationResult<Boolean> result = evaluator.evaluateFlag(Boolean.class, "broken", new MutableContext());
            assertThat(result.getValue()).isTrue();
            assertThat(result.getVariant()).isEqualTo("a");
            assertThat(result.getReason()).isEqualTo("STATIC");
            assertThat(evaluator.awaitValidation(WAIT)).isTrue();
            assertThat(warnings).isEmpty();
        }
    }

    @ParameterizedTest(name = "compileCache={0}")
    @CsvSource({"false", "true"})
    void strictRejectsASchemaError(boolean compileCache) throws Exception {
        List<ValidationWarnings> warnings = new CopyOnWriteArrayList<>();
        try (FlagEvaluator evaluator = evaluator(FlagEvaluator.ValidationMode.STRICT, compileCache, warnings)) {
            UpdateStateResult result = evaluator.updateState(BROKEN);
            assertThat(result.isSuccess()).isFalse();
            assertThat(result.getError()).isNotEmpty();
            assertThat(evaluator.awaitValidation(WAIT)).isTrue();
            assertThat(warnings).isEmpty();
        }
    }
}
