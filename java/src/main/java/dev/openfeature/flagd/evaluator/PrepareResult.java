package dev.openfeature.flagd.evaluator;

import java.math.BigInteger;
import java.util.Map;

/**
 * Result of the {@code prepare_flags} WASM export (compile-cache mode): the usual
 * {@code update_state} fields plus, per targeting flag, its content hash and payload
 * ({@code cacheFlags}), and a definition hash per flag ({@code hashes}) for host-side
 * {@code changedFlags}.
 */
final class PrepareResult extends UpdateStateResult {

    private Map<String, PreparedFlag> cacheFlags;
    private Map<String, String> hashes;

    public Map<String, PreparedFlag> getCacheFlags() {
        return cacheFlags;
    }

    public void setCacheFlags(Map<String, PreparedFlag> cacheFlags) {
        this.cacheFlags = cacheFlags;
    }

    public Map<String, String> getHashes() {
        return hashes;
    }

    public void setHashes(Map<String, String> hashes) {
        this.hashes = hashes;
    }

    /** One targeting flag as the host stores it. */
    static final class PreparedFlag {
        // A u64 in JSON; may exceed Long.MAX_VALUE, so read it as a BigInteger.
        private BigInteger hash;
        private String payload;

        public BigInteger getHash() {
            return hash;
        }

        public void setHash(BigInteger hash) {
            this.hash = hash;
        }

        public String getPayload() {
            return payload;
        }

        public void setPayload(String payload) {
            this.payload = payload;
        }
    }
}
