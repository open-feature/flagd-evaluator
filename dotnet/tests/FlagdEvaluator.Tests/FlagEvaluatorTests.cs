using System.Text.Json;
using FluentAssertions;
using Xunit;

namespace FlagdEvaluator.Tests;

public class FlagEvaluatorTests : IDisposable
{
    private readonly FlagEvaluator _evaluator;

    public FlagEvaluatorTests()
    {
        _evaluator = new FlagEvaluator(new FlagEvaluatorOptions
        {
            PermissiveValidation = true,
        });
    }

    public void Dispose() => _evaluator.Dispose();

    private static FlagEvaluator CreateEvaluator(int poolSize = 0, bool permissive = true, bool compileCache = true)
    {
        return new FlagEvaluator(new FlagEvaluatorOptions
        {
            PoolMin = poolSize > 0 ? poolSize : 2,
            PoolMax = poolSize > 0 ? poolSize : 4,
            PermissiveValidation = permissive,
            UseCompileCache = compileCache,
        });
    }

    [Fact]
    public void SimpleBooleanFlag()
    {
        var config = """
        {
            "flags": {
                "simple-flag": {
                    "state": "ENABLED",
                    "defaultVariant": "on",
                    "variants": {
                        "on": true,
                        "off": false
                    }
                }
            }
        }
        """;

        var result = _evaluator.UpdateState(config);
        result.Success.Should().BeTrue();
        result.ChangedFlags.Should().Contain("simple-flag");

        var eval = _evaluator.EvaluateFlag("simple-flag", new Dictionary<string, object?>());
        eval.Value!.Value.GetBoolean().Should().BeTrue();
        eval.Variant.Should().Be("on");
        eval.Reason.Should().Be("STATIC");
        eval.IsError.Should().BeFalse();
    }

    [Fact]
    public void StringFlag()
    {
        var config = """
        {
            "flags": {
                "color-flag": {
                    "state": "ENABLED",
                    "defaultVariant": "red",
                    "variants": {
                        "red": "red",
                        "blue": "blue",
                        "green": "green"
                    }
                }
            }
        }
        """;

        var result = _evaluator.UpdateState(config);
        result.Success.Should().BeTrue();

        var eval = _evaluator.EvaluateFlag("color-flag", new Dictionary<string, object?>());
        eval.Value!.Value.GetString().Should().Be("red");
        eval.Variant.Should().Be("red");
    }

    [Fact]
    public void NumericFlag()
    {
        var config = """
        {
            "flags": {
                "number-flag": {
                    "state": "ENABLED",
                    "defaultVariant": "default",
                    "variants": {
                        "default": 42,
                        "large": 1000
                    }
                }
            }
        }
        """;

        _evaluator.UpdateState(config);

        var eval = _evaluator.EvaluateFlag("number-flag", new Dictionary<string, object?>());
        eval.Value!.Value.GetInt32().Should().Be(42);
    }

    [Fact]
    public void TargetingRule_Match()
    {
        var config = """
        {
            "flags": {
                "user-flag": {
                    "state": "ENABLED",
                    "defaultVariant": "default",
                    "variants": {
                        "default": false,
                        "premium": true
                    },
                    "targeting": {
                        "if": [
                            { "==": [{ "var": "email" }, "premium@example.com"] },
                            "premium",
                            null
                        ]
                    }
                }
            }
        }
        """;

        _evaluator.UpdateState(config);

        var ctx = new Dictionary<string, object?> { ["email"] = "premium@example.com" };
        var eval = _evaluator.EvaluateFlag("user-flag", ctx);
        eval.Value!.Value.GetBoolean().Should().BeTrue();
        eval.Variant.Should().Be("premium");
        eval.Reason.Should().Be("TARGETING_MATCH");
    }

    [Fact]
    public void TargetingRule_NoMatch()
    {
        var config = """
        {
            "flags": {
                "user-flag": {
                    "state": "ENABLED",
                    "defaultVariant": "default",
                    "variants": {
                        "default": false,
                        "premium": true
                    },
                    "targeting": {
                        "if": [
                            { "==": [{ "var": "email" }, "premium@example.com"] },
                            "premium",
                            null
                        ]
                    }
                }
            }
        }
        """;

        _evaluator.UpdateState(config);

        var ctx = new Dictionary<string, object?> { ["email"] = "regular@example.com" };
        var eval = _evaluator.EvaluateFlag("user-flag", ctx);
        eval.Value!.Value.GetBoolean().Should().BeFalse();
        eval.Variant.Should().Be("default");
    }

    [Fact]
    public void FlagNotFound()
    {
        _evaluator.UpdateState("""{"flags": {}}""");

        var eval = _evaluator.EvaluateFlag("nonexistent-flag", new Dictionary<string, object?>());
        eval.Reason.Should().Be("ERROR");
        eval.ErrorCode.Should().Be("FLAG_NOT_FOUND");
    }

    [Fact]
    public void DisabledFlag()
    {
        var config = """
        {
            "flags": {
                "disabled-flag": {
                    "state": "DISABLED",
                    "defaultVariant": "off",
                    "variants": {
                        "on": true,
                        "off": false
                    }
                }
            }
        }
        """;

        _evaluator.UpdateState(config);

        var eval = _evaluator.EvaluateFlag("disabled-flag", new Dictionary<string, object?>());
        eval.Reason.Should().Be("DISABLED");
        // Disabled flags return null value
        (eval.Value == null || eval.Value.Value.ValueKind == JsonValueKind.Null).Should().BeTrue();
    }

    [Fact]
    public void ContextEnrichment()
    {
        var config = """
        {
            "flags": {
                "targeting-key-flag": {
                    "state": "ENABLED",
                    "defaultVariant": "default",
                    "variants": {
                        "default": "unknown",
                        "known": "known-user"
                    },
                    "targeting": {
                        "if": [
                            { "!=": [{ "var": "targetingKey" }, ""] },
                            "known",
                            null
                        ]
                    }
                }
            }
        }
        """;

        _evaluator.UpdateState(config);

        var ctx = new Dictionary<string, object?> { ["targetingKey"] = "user-123" };
        var eval = _evaluator.EvaluateFlag("targeting-key-flag", ctx);
        eval.Value!.Value.GetString().Should().Be("known-user");
        eval.Reason.Should().Be("TARGETING_MATCH");
    }

    [Fact]
    public void UpdateStateChangedFlags()
    {
        var config1 = """
        {
            "flags": {
                "flag-a": {
                    "state": "ENABLED",
                    "defaultVariant": "on",
                    "variants": { "on": true }
                }
            }
        }
        """;

        var result1 = _evaluator.UpdateState(config1);
        result1.Success.Should().BeTrue();
        result1.ChangedFlags.Should().Contain("flag-a");

        var config2 = """
        {
            "flags": {
                "flag-a": {
                    "state": "DISABLED",
                    "defaultVariant": "off",
                    "variants": { "off": false }
                },
                "flag-b": {
                    "state": "ENABLED",
                    "defaultVariant": "on",
                    "variants": { "on": true }
                }
            }
        }
        """;

        var result2 = _evaluator.UpdateState(config2);
        result2.Success.Should().BeTrue();
        result2.ChangedFlags.Should().Contain("flag-a");
        result2.ChangedFlags.Should().Contain("flag-b");
    }

    [Fact]
    public void RequiredContextKeys()
    {
        var config = """
        {
            "flags": {
                "targeted-flag": {
                    "state": "ENABLED",
                    "defaultVariant": "off",
                    "variants": { "on": true, "off": false },
                    "targeting": {
                        "if": [
                            { "==": [{ "var": "email" }, "admin@example.com"] },
                            "on", "off"
                        ]
                    }
                },
                "static-flag": {
                    "state": "ENABLED",
                    "defaultVariant": "on",
                    "variants": { "on": true }
                }
            }
        }
        """;

        var result = _evaluator.UpdateState(config);
        result.Success.Should().BeTrue();

        // The host keeps a context filter for the targeted flag
        var filters = _evaluator.Cache.ContextFilters;
        filters.Should().ContainKey("targeted-flag");
        filters["targeted-flag"].Keys.Should().Contain("email");

        // Static flags should not have required context keys
        filters.Should().NotContainKey("static-flag");
    }

    [Fact]
    public void FlagsReadingTheSameKeysShareOneFilter()
    {
        // Each distinct key list is written once (#365): flags whose rules
        // read the same keys share one filter, after a whole load and after
        // an incremental one (stateful mode: the load_flags response).
        using var evaluator = CreateEvaluator(compileCache: false);
        static string Rule(string key, string want) =>
            "{\"state\":\"ENABLED\",\"defaultVariant\":\"off\",\"variants\":{\"on\":\"on\",\"off\":\"off\"},"
            + "\"targeting\":{\"if\":[{\"==\":[{\"var\":\"" + key + "\"},\"" + want + "\"]},\"on\",\"off\"]}}";
        static string Config(string? changed)
        {
            var flags = new List<string> { $"\"email\":{Rule("email", "a@b.c")}" };
            for (int i = 0; i < 8; i++)
                flags.Add($"\"f{i}\":{Rule("tier", changed != null && i < 2 ? changed : "gold")}");
            return "{\"flags\":{" + string.Join(",", flags) + "}}";
        }

        evaluator.UpdateState(Config(null)).Success.Should().BeTrue();
        var filters = evaluator.Cache.ContextFilters;
        for (int i = 1; i < 8; i++)
            filters[$"f{i}"].Should().BeSameAs(filters["f0"]);
        filters["email"].Should().NotBeSameAs(filters["f0"]);
        filters["f7"].Keys.Should().Contain("tier");

        // f0 and f1 change: the incremental response lists their keys once.
        evaluator.UpdateState(Config("silver")).Success.Should().BeTrue();
        filters = evaluator.Cache.ContextFilters;
        filters["f1"].Should().BeSameAs(filters["f0"]);
        filters["f1"].Keys.Should().Contain("tier");
        var ctx = new Dictionary<string, object?> { ["targetingKey"] = "u", ["tier"] = "silver" };
        evaluator.EvaluateString("f1", ctx, "x").Value.Should().Be("on");
        evaluator.EvaluateString("f7", ctx, "x").Value.Should().Be("off");
    }

    [Fact]
    public void FlagIndices()
    {
        var config = """
        {
            "flags": {
                "flagB": {
                    "state": "ENABLED",
                    "defaultVariant": "on",
                    "variants": { "on": true }
                },
                "flagA": {
                    "state": "ENABLED",
                    "defaultVariant": "off",
                    "variants": { "off": false }
                }
            }
        }
        """;

        // Flag indices are a stateful-mode result: compile-cache mode keys flags by content hash.
        using var stateful = new FlagEvaluator(new FlagEvaluatorOptions
        {
            PermissiveValidation = true,
            UseCompileCache = false,
        });
        var result = stateful.UpdateState(config);
        result.Success.Should().BeTrue();
        var indices = stateful.Cache.FlagIndices;
        indices.Should().ContainKey("flagA");
        indices.Should().ContainKey("flagB");
        // Indices should be in sorted order
        indices["flagA"].Should().Be(0u);
        indices["flagB"].Should().Be(1u);
    }

    [Fact]
    public void FilteredContextEvaluation()
    {
        var config = """
        {
            "flags": {
                "email-flag": {
                    "state": "ENABLED",
                    "defaultVariant": "default",
                    "variants": { "default": false, "premium": true },
                    "targeting": {
                        "if": [
                            { "==": [{ "var": "email" }, "admin@example.com"] },
                            "premium", null
                        ]
                    }
                }
            }
        }
        """;

        _evaluator.UpdateState(config);

        // Large context — only "email" matters
        var ctx = new Dictionary<string, object?>
        {
            ["targetingKey"] = "user-123",
            ["email"] = "admin@example.com",
            ["name"] = "Admin User",
            ["age"] = 30,
            ["country"] = "US",
            ["tier"] = "premium",
            ["department"] = "engineering",
        };

        var eval = _evaluator.EvaluateFlag("email-flag", ctx);
        eval.Value!.Value.GetBoolean().Should().BeTrue();
        eval.Variant.Should().Be("premium");
        eval.Reason.Should().Be("TARGETING_MATCH");

        // Non-matching email
        var ctx2 = new Dictionary<string, object?>
        {
            ["targetingKey"] = "user-456",
            ["email"] = "regular@example.com",
            ["name"] = "Regular User",
            ["age"] = 25,
        };
        var eval2 = _evaluator.EvaluateFlag("email-flag", ctx2);
        eval2.Value!.Value.GetBoolean().Should().BeFalse();
        eval2.Variant.Should().Be("default");
    }

    [Fact]
    public void PreEvaluatedCache()
    {
        var config = """
        {
            "flags": {
                "static-flag": {
                    "state": "ENABLED",
                    "defaultVariant": "on",
                    "variants": { "on": true, "off": false }
                },
                "disabled-flag": {
                    "state": "DISABLED",
                    "defaultVariant": "on",
                    "variants": { "on": true, "off": false }
                }
            }
        }
        """;

        _evaluator.UpdateState(config);

        // These should be served from pre-evaluated cache (context is ignored)
        var ctx = new Dictionary<string, object?>
        {
            ["targetingKey"] = "user-1",
            ["anything"] = "value",
        };

        var eval = _evaluator.EvaluateFlag("static-flag", ctx);
        eval.Value!.Value.GetBoolean().Should().BeTrue();
        eval.Reason.Should().Be("STATIC");

        var eval2 = _evaluator.EvaluateFlag("disabled-flag", ctx);
        eval2.Reason.Should().Be("DISABLED");
    }

    [Fact]
    public void ConcurrentAccess()
    {
        var config = """
        {
            "flags": {
                "concurrent-flag": {
                    "state": "ENABLED",
                    "defaultVariant": "on",
                    "variants": { "on": true, "off": false },
                    "targeting": {
                        "if": [
                            { "==": [{ "var": "user" }, "admin"] },
                            "on", "off"
                        ]
                    }
                }
            }
        }
        """;

        _evaluator.UpdateState(config);

        var errors = new System.Collections.Concurrent.ConcurrentBag<string>();
        var tasks = new Task[20];

        for (int i = 0; i < 20; i++)
        {
            int id = i;
            tasks[i] = Task.Run(() =>
            {
                var ctx = new Dictionary<string, object?> { ["user"] = "admin" };
                var result = _evaluator.EvaluateFlag("concurrent-flag", ctx);
                if (!result.Value!.Value.GetBoolean())
                    errors.Add($"Thread {id}: expected true, got {result.Value}");
            });
        }

        Task.WaitAll(tasks);
        errors.Should().BeEmpty();
    }

    [Fact]
    public void TypedEvaluators()
    {
        var config = """
        {
            "flags": {
                "bool-flag": {
                    "state": "ENABLED",
                    "defaultVariant": "on",
                    "variants": { "on": true, "off": false }
                },
                "string-flag": {
                    "state": "ENABLED",
                    "defaultVariant": "hello",
                    "variants": { "hello": "world" }
                },
                "int-flag": {
                    "state": "ENABLED",
                    "defaultVariant": "val",
                    "variants": { "val": 42 }
                },
                "float-flag": {
                    "state": "ENABLED",
                    "defaultVariant": "val",
                    "variants": { "val": 3.14 }
                }
            }
        }
        """;

        _evaluator.UpdateState(config);
        var ctx = new Dictionary<string, object?>();

        _evaluator.EvaluateBoolean("bool-flag", ctx, false).Value.Should().BeTrue();
        _evaluator.EvaluateString("string-flag", ctx, "default").Value.Should().Be("world");
        _evaluator.EvaluateInteger("int-flag", ctx, 0).Value.Should().Be(42);
        _evaluator.EvaluateDouble("float-flag", ctx, 0.0).Value.Should().Be(3.14);

        // Test defaults for missing flags
        _evaluator.EvaluateBoolean("missing", ctx, true).Value.Should().BeTrue();
        _evaluator.EvaluateString("missing", ctx, "fallback").Value.Should().Be("fallback");
        _evaluator.EvaluateInteger("missing", ctx, 99).Value.Should().Be(99);
        _evaluator.EvaluateDouble("missing", ctx, 1.5).Value.Should().Be(1.5);
    }

    [Fact]
    public void GenerationGuard()
    {
        // Small pool to increase contention window; flag indices are stateful mode.
        using var eval = CreateEvaluator(poolSize: 2, compileCache: false);

        var configA = """
        {
            "flags": {
                "aaa-pad-1": {
                    "state": "ENABLED",
                    "defaultVariant": "v",
                    "variants": { "v": "PADDING_A1" }
                },
                "aaa-pad-2": {
                    "state": "ENABLED",
                    "defaultVariant": "v",
                    "variants": { "v": "PADDING_A2" }
                },
                "probe": {
                    "state": "ENABLED",
                    "defaultVariant": "no",
                    "variants": { "yes": "AAA", "no": "default-A" },
                    "targeting": {
                        "if": [{ "==": [{ "var": "tier" }, "premium"] }, "yes", null]
                    }
                }
            }
        }
        """;

        var configB = """
        {
            "flags": {
                "zzz-pad-3": {
                    "state": "ENABLED",
                    "defaultVariant": "v",
                    "variants": { "v": "PADDING_B3" }
                },
                "zzz-pad-4": {
                    "state": "ENABLED",
                    "defaultVariant": "v",
                    "variants": { "v": "PADDING_B4" }
                },
                "zzz-pad-5": {
                    "state": "ENABLED",
                    "defaultVariant": "v",
                    "variants": { "v": "PADDING_B5" }
                },
                "probe": {
                    "state": "ENABLED",
                    "defaultVariant": "no",
                    "variants": { "yes": "BBB", "no": "default-B" },
                    "targeting": {
                        "if": [{ "==": [{ "var": "tier" }, "premium"] }, "yes", null]
                    }
                }
            }
        }
        """;

        var validValues = new HashSet<string> { "AAA", "BBB", "default-A", "default-B" };

        eval.UpdateState(configA);

        var errors = new System.Collections.Concurrent.ConcurrentBag<string>();
        var cts = new CancellationTokenSource();
        var evalTasks = new Task[8];

        // Evaluator threads: continuously evaluate "probe" and verify results
        for (int g = 0; g < evalTasks.Length; g++)
        {
            int id = g;
            evalTasks[g] = Task.Run(() =>
            {
                var ctx = new Dictionary<string, object?> { ["tier"] = "premium", ["targetingKey"] = "user-1" };
                while (!cts.IsCancellationRequested)
                {
                    var result = eval.EvaluateFlag("probe", ctx);
                    var val = result.Value.HasValue ? result.Value.Value.GetString() : null;
                    if (val == null || !validValues.Contains(val))
                    {
                        errors.Add($"Thread {id}: INVALID value '{val}' (variant={result.Variant} reason={result.Reason})");
                    }
                }
            });
        }

        // Updater: rapidly alternate configs to maximize the race window
        for (int i = 0; i < 50; i++)
        {
            eval.UpdateState(i % 2 == 0 ? configB : configA);
        }

        cts.Cancel();
        Task.WaitAll(evalTasks);

        errors.Should().BeEmpty();
    }

    [Fact]
    public void PoolSize1()
    {
        // Regression test: single instance pool should work correctly
        using var eval = CreateEvaluator(poolSize: 1);

        var config = """
        {
            "flags": {
                "single-pool-flag": {
                    "state": "ENABLED",
                    "defaultVariant": "on",
                    "variants": { "on": true, "off": false },
                    "targeting": {
                        "if": [
                            { "==": [{ "var": "user" }, "admin"] },
                            "on", "off"
                        ]
                    }
                }
            }
        }
        """;

        eval.UpdateState(config);

        var ctx = new Dictionary<string, object?> { ["user"] = "admin" };
        var result = eval.EvaluateFlag("single-pool-flag", ctx);
        result.Value!.Value.GetBoolean().Should().BeTrue();
        result.Variant.Should().Be("on");
        result.Reason.Should().Be("TARGETING_MATCH");
    }
}

public class FlagSetMetadataTests : IDisposable
{
    private readonly FlagEvaluator _evaluator = new();

    public void Dispose() => _evaluator.Dispose();

    [Fact]
    public void UpdateStateReturnsFlagSetMetadata_WhenPresent()
    {
        var config = """
        {
            "metadata": {
                "flagSet": "my-flag-set",
                "version": "1.0.0",
                "environment": "production"
            },
            "flags": {
                "someFlag": {
                    "state": "ENABLED",
                    "defaultVariant": "on",
                    "variants": { "on": true, "off": false }
                }
            }
        }
        """;

        var result = _evaluator.UpdateState(config);

        result.Success.Should().BeTrue();
        var meta = _evaluator.GetFlagSetMetadata();
        meta.Should().ContainKey("flagSet");
        meta.Should().ContainKey("version");
        meta.Should().ContainKey("environment");
    }

    [Fact]
    public void FlagSetMetadata_IsEmptyWhenAbsent()
    {
        var config = """
        {
            "flags": {
                "someFlag": {
                    "state": "ENABLED",
                    "defaultVariant": "on",
                    "variants": { "on": true }
                }
            }
        }
        """;

        var result = _evaluator.UpdateState(config);

        result.Success.Should().BeTrue();
        _evaluator.GetFlagSetMetadata().Should().NotBeNull().And.BeEmpty();
    }

    [Fact]
    public void GetFlagSetMetadata_ReturnsCachedMetadata()
    {
        var config = """
        {
            "metadata": { "owner": "team-a" },
            "flags": {
                "f": {
                    "state": "ENABLED",
                    "defaultVariant": "on",
                    "variants": { "on": true }
                }
            }
        }
        """;

        _evaluator.UpdateState(config);
        var meta = _evaluator.GetFlagSetMetadata();

        meta.Should().ContainKey("owner");
    }

    [Fact]
    public void GetFlagSetMetadata_ReturnsEmpty_WhenNoMetadata()
    {
        var config = """
        {
            "flags": {
                "f": {
                    "state": "ENABLED",
                    "defaultVariant": "on",
                    "variants": { "on": true }
                }
            }
        }
        """;

        _evaluator.UpdateState(config);
        _evaluator.GetFlagSetMetadata().Should().NotBeNull().And.BeEmpty();
    }
}
