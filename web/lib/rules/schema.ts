// JSON Schema (2020-12) of the rule model, written from docs/api.md, the
// architecture's rule model and the engine's config structs (routes, upstreams,
// rate limits, breakers, faults, retries and hedges). The engine decodes
// strictly, so every object refuses unknown fields.
//
// The editor prefers the engine's own `GET /rules/schema` when it is served
// and falls back to this copy. Cross-field rules the schema cannot say
// (upstream names that exist, jitter_ms <= ms, duplicate matchers) are left
// to POST /rules/validate.

export const DURATION_PATTERN = "^(0|([0-9]+(\\.[0-9]*)?(ns|us|µs|μs|ms|s|m|h))+)$";
export const HEDGE_AFTER_PATTERN =
  "^([pP](5[0-9]|[6-9][0-9])(\\.[0-9]+)?|([0-9]+(\\.[0-9]*)?(ns|us|µs|μs|ms|s|m|h))+)$";
export const LIMIT_KEY_PATTERN = "^(|ip|header:.+)$";

const METHODS = ["GET", "HEAD", "POST", "PUT", "PATCH", "DELETE", "OPTIONS", "CONNECT", "TRACE"];

const duration = (description: string) => ({
  type: "string",
  pattern: DURATION_PATTERN,
  description,
});

export const RULES_SCHEMA = {
  $schema: "https://json-schema.org/draft/2020-12/schema",
  $id: "https://chokepoint.local/schemas/rules.json",
  title: "Chokepoint rules",
  type: "object",
  additionalProperties: false,
  required: ["routes"],
  properties: {
    version: {
      type: "integer",
      minimum: 0,
      description: "Ignored on write: the proxy numbers every applied version itself.",
    },
    upstreams: {
      type: "object",
      description: "Named forwarding targets; routes refer to them by name.",
      maxProperties: 1000,
      additionalProperties: { $ref: "#/$defs/upstream" },
    },
    routes: {
      type: "array",
      description: "Routes, matched by the longest path prefix.",
      maxItems: 1000,
      items: { $ref: "#/$defs/route" },
    },
  },
  $defs: {
    url: { type: "string", pattern: "^https?://", description: "Absolute http(s) URL." },
    upstream: {
      // Object form { url, endpoints }, a plain URL string, or a list of URLs.
      type: ["object", "string", "array"],
      additionalProperties: false,
      properties: {
        url: { $ref: "#/$defs/url" },
        endpoints: { type: "array", maxItems: 64, items: { $ref: "#/$defs/url" } },
      },
      items: { $ref: "#/$defs/url" },
      maxItems: 64,
    },
    route: {
      type: "object",
      additionalProperties: false,
      required: ["match", "upstream"],
      properties: {
        match: {
          type: "object",
          additionalProperties: false,
          required: ["path_prefix"],
          properties: {
            path_prefix: {
              type: "string",
              pattern: "^/",
              description: "Path prefix, matched at segment boundaries.",
            },
            method: {
              type: "array",
              maxItems: 16,
              items: { enum: METHODS },
              description: "Methods; empty matches every method.",
            },
          },
        },
        upstream: {
          type: "string",
          minLength: 1,
          description: "Name of an upstream, or a literal http(s) URL.",
        },
        rate_limit: {
          type: "object",
          additionalProperties: false,
          required: ["algo", "limit", "window"],
          properties: {
            algo: { enum: ["token_bucket", "sliding_window"] },
            limit: { type: "integer", minimum: 1 },
            window: duration("Window of the limit, e.g. 1s."),
            key: {
              type: "string",
              pattern: LIMIT_KEY_PATTERN,
              description: 'Bucket key: "" (one per route), ip, or header:<Name>.',
            },
          },
        },
        breaker: {
          type: "object",
          additionalProperties: false,
          required: ["error_rate", "min_requests", "open_for"],
          properties: {
            error_rate: { type: "number", exclusiveMinimum: 0, maximum: 1 },
            min_requests: { type: "integer", minimum: 1 },
            open_for: duration("How long the breaker stays open before probing."),
          },
        },
        faults: {
          type: "array",
          maxItems: 16,
          items: { $ref: "#/$defs/fault" },
        },
        retry: {
          type: "object",
          additionalProperties: false,
          required: ["attempts", "budget_ratio"],
          properties: {
            attempts: { type: "integer", minimum: 2, maximum: 5 },
            budget_ratio: { type: "number", exclusiveMinimum: 0, maximum: 1 },
            min_per_second: { type: "integer", minimum: 0, maximum: 1000 },
            on: {
              type: "array",
              maxItems: 16,
              items: { type: "string", pattern: "^(connect_error|5[0-9][0-9])$" },
            },
            backoff: duration("Base of the exponential back-off, at most 5s."),
          },
        },
        hedge: {
          type: "object",
          additionalProperties: false,
          required: ["after"],
          properties: {
            after: {
              type: "string",
              pattern: HEDGE_AFTER_PATTERN,
              description: "A percentile p50..p99.9 of upstream time, or a duration.",
            },
            max_extra: { type: "integer", minimum: 0, maximum: 2 },
            budget_ratio: { type: "number", minimum: 0, maximum: 1 },
            min_delay: duration("Floor of a percentile delay."),
            max_delay: duration("Ceiling of a percentile delay."),
          },
        },
        timeout: duration("Upstream inactivity timeout before the response headers."),
        body_timeout: duration("Idle timeout for the request body."),
      },
    },
    fault: {
      type: "object",
      additionalProperties: false,
      required: ["type", "probability"],
      properties: {
        type: { enum: ["delay", "status", "drop"] },
        ms: { type: "integer", minimum: 1, maximum: 60000 },
        jitter_ms: { type: "integer", minimum: 0, maximum: 60000 },
        code: { type: "integer", minimum: 200, maximum: 599 },
        body: { type: "string", maxLength: 4096 },
        probability: { type: "number", minimum: 0, maximum: 1 },
      },
      allOf: [
        {
          if: { properties: { type: { const: "delay" } } },
          then: { required: ["ms"], properties: { code: false, body: false } },
        },
        {
          if: { properties: { type: { const: "status" } } },
          then: { required: ["code"], properties: { ms: false, jitter_ms: false } },
        },
        {
          if: { properties: { type: { const: "drop" } } },
          then: { properties: { ms: false, jitter_ms: false, code: false, body: false } },
        },
      ],
    },
  },
} as const;

export type JsonSchema = Record<string, unknown>;
