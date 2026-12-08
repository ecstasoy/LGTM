# Request limits

The API validates the entire request body before authentication, rate-limit accounting,
JSON decoding, webhook HMAC verification, or handler side effects. The GitHub webhook
accepts at most **25 MiB (26,214,400 bytes)**; every other API route accepts at most
**1 MiB (1,048,576 bytes)**. Both declared Content-Length and unknown/chunked bodies
are bounded with http.MaxBytesReader. A valid JSON prefix followed by excessive
trailing bytes still returns **413**. In-limit malformed JSON and invalid webhook
signatures keep their existing error responses. The webhook handler also enforces
its limit when mounted directly. Rejected HTTP/1 uploads close the connection and
expire its read deadline so an unfinished chunked body cannot delay the 413 while
the server tries to drain it. Valid, fully consumed bodies keep normal keep-alive
behavior; HTTP/2 rejection is scoped to the request stream.

## Server and streaming responses

| Limit | Default |
| --- | --- |
| Request headers | 5 seconds |
| Entire request read, including body | 30 seconds |
| Ordinary response writes | 30 seconds |
| Idle keep-alive connection | 120 seconds |
| Each SSE write or flush | 30 seconds |
| Entire web review or steer | 5 minutes |

Review and steer replace the server's inherited write deadline before doing work.
Their SSE writer sets a fresh deadline for each actual write and flush, then clears
it while waiting for the next event. This covers initial metadata, cached replay,
stage output, steer output, and agent callbacks. Healthy streams can exceed the
ordinary 30-second response limit. A blocked or failed write/flush cancels the
review context, including downstream HTTP calls. Flush errors are obtained from
the underlying HTTP writer because Gin's Flush method does not return errors.

The review/steer context starts on handler entry and covers fetching, indexing,
context construction, model stages, and persistence. Earlier caller deadlines
and cancellation win. A deadline produces an error frame and terminal done frame
when the stream is still writable (or an HTTP error before streaming starts).
Canceled reviews are not persisted as completed results; persistence uses the
same context. Upstream timeout or cancellation also terminates an agent follow-up
with error/done frames even if some text already streamed; that partial answer is
not marked complete or appended to conversation memory. The existing five-minute
webhook review deadline remains in place.

## Upstream calls

| Limit | LLM | Embedding |
| --- | --- | --- |
| TCP connect | 10 seconds | 10 seconds |
| TLS handshake | 10 seconds | 10 seconds |
| Response headers | 60 seconds | 15 seconds |
| Total call | 5 minutes per Stream, including retries | 30 seconds per HTTP batch |
| Response body idle | 60 seconds | Covered by batch deadline |

LLM body-idle timing begins when headers arrive, including the wait for the first
body byte. Every incoming byte refreshes it, including partial SSE lines and
comments. It is not a 60-second total-stream cap. Transient connection failures
and retryable HTTP statuses retain the three-attempt policy; streams are never
retried after output begins. Once connected, the byte-idle cancellation cause also
reaches the parser and output queue, so a paused consumer or buffered DONE cannot
hide an expired stream. A failed connection attempt has its own cancellation
scope and cannot cancel a later successful retry. Bodies and timers are
closed/stopped at termination.

Embedding inputs are split into batches of at most 2048. Each batch receives its
own deadline, including JSON response reads. A failed batch returns an error
rather than partial embeddings. LLM total/idle limits and embedding batch limits
also apply with injected HTTP clients; custom transports remain responsible for
honoring request contexts during connection/header waits. Default transports are
private clones and never mutate http.DefaultClient or shared transports.

These defaults are internal constants/settings, with shorter injected durations
in tests. No new environment variables are required.
