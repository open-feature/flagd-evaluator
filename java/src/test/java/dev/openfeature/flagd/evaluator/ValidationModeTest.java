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
    void noHandlerCallAfterClose() throws Exception {
        AtomicBoolean closeReturned = new AtomicBoolean();
        AtomicInteger lateCalls = new AtomicInteger();
        FlagEvaluator evaluator = FlagEvaluator.builder()
                .validationMode(FlagEvaluator.ValidationMode.PERMISSIVE)
                .validationWarningHandler(w -> {
                    if (closeReturned.get()) {
                        lateCalls.incrementAndGet();
                    }
                })
                .build();
        for (int i = 0; i < 5; i++) {
            assertThat(evaluator.updateState(BROKEN.replace("broken", "broken" + i)).isSuccess()).isTrue();
        }
        evaluator.close();
        closeReturned.set(true);
        // close() joined the worker: nothing is pending or running.
        assertThat(evaluator.awaitValidation(Duration.ZERO)).isTrue();
        Thread.sleep(100);
        assertThat(lateCalls).hasValue(0);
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
