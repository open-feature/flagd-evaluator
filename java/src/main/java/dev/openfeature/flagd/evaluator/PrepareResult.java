package dev.openfeature.flagd.evaluator;

import java.math.BigInteger;
import java.util.Map;

/**
 * Result of the {@code prepare_flags_since} WASM export (compile-cache mode): the
 * {@link UpdateResponse} fields plus, per targeting flag, its content hash and payload
 * ({@code cacheFlags}), and a definition hash per flag ({@code hashes}) for host-side
 * {@code changedFlags}.
 *
 * <p>An incremental response ({@code incremental}) holds only the flags that changed since the
 * reuse tokens the host sent; {@code stale} are the indices of the sent tokens that matched no
 * flag (changed or removed), and {@code reuse} is the token of each flag in the response that a
 * later call can send back (48 hex digits, opaque to the host).
 */
final class PrepareResult extends UpdateResponse {

    private Map<String, PreparedFlag> cacheFlags;
    private Map<String, String> hashes;
    private boolean incremental;
    private int[] stale;
    private Map<String, String> reuse;

    public boolean isIncremental() {
        return incremental;
    }

    public void setIncremental(boolean incremental) {
        this.incremental = incremental;
    }

    public int[] getStale() {
        return stale;
    }

    public void setStale(int[] stale) {
        this.stale = stale;
    }

    public Map<String, String> getReuse() {
        return reuse;
    }

    public void setReuse(Map<String, String> reuse) {
        this.reuse = reuse;
    }

    /** The bytes of a reuse token: one record of {@code known}. */
    static final int TOKEN_BYTES = 24;

    /**
     * Decodes a reuse token (hex digits) into its {@code known} record.
     *
     * @throws IllegalArgumentException when it is not {@code 2 * TOKEN_BYTES} hex digits
     */
    static byte[] tokenRecord(String hex) {
        if (hex == null || hex.length() != 2 * TOKEN_BYTES) {
            throw new IllegalArgumentException("reuse token of " + (hex == null ? 0 : hex.length())
                    + " hex digits, want " + 2 * TOKEN_BYTES);
        }
        byte[] record = new byte[TOKEN_BYTES];
        for (int i = 0; i < TOKEN_BYTES; i++) {
            int hi = Character.digit(hex.charAt(2 * i), 16);
            int lo = Character.digit(hex.charAt(2 * i + 1), 16);
            if (hi < 0 || lo < 0) {
                throw new IllegalArgumentException("reuse token is not hex: " + hex);
            }
            record[i] = (byte) (hi << 4 | lo);
        }
        return record;
    }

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
