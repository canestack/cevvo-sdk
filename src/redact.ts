const REDACTED = "[REDACTED]";

function normalizeSecrets(secrets: Iterable<string | undefined | null>): string[] {
  const unique = new Set<string>();
  for (const raw of secrets) {
    if (typeof raw !== "string") continue;
    const value = raw.trim();
    if (!value) continue;
    unique.add(value);
    const encoded = encodeURIComponent(value);
    if (encoded !== value) {
      unique.add(encoded);
    }
  }
  return [...unique].sort((a, b) => b.length - a.length);
}

/** Replace every supplied secret value (raw or URL-encoded) with [REDACTED]. */
export function redactSecrets(text: string, secrets: Iterable<string | undefined | null>): string {
  const list = normalizeSecrets(secrets);
  if (list.length === 0 || text.length === 0) return text;
  let result = text;
  for (const secret of list) {
    if (result.includes(secret)) {
      result = result.split(secret).join(REDACTED);
    }
  }
  return result;
}

export function createRedactor(secrets: Iterable<string | undefined | null>): (text: string) => string {
  const list = normalizeSecrets(secrets);
  if (list.length === 0) return (text: string) => text;
  return (text: string) => {
    if (text.length === 0) return text;
    let result = text;
    for (const secret of list) {
      if (result.includes(secret)) {
        result = result.split(secret).join(REDACTED);
      }
    }
    return result;
  };
}

export function extendRedactor(
  base: (text: string) => string,
  extraSecrets: Iterable<string | undefined | null>,
): (text: string) => string {
  const extra = createRedactor(extraSecrets);
  return (text: string) => extra(base(text));
}

export function sanitizeMessage(err: unknown, redact: (text: string) => string): string {
  if (err instanceof Error) {
    return redact(err.message || err.name);
  }
  return redact(String(err));
}
