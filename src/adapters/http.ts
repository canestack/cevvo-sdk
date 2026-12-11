import { sanitizeMessage } from "../redact.js";

const MAX_ERROR_BODY_LENGTH = 240;

export async function performFetch(
  fetchImpl: typeof fetch,
  url: string,
  init: RequestInit,
  providerLabel: string,
  redact: (text: string) => string,
): Promise<Response> {
  let res: Response;
  try {
    res = await fetchImpl(url, init);
  } catch (err) {
    throw new Error(`${providerLabel} request failed: ${sanitizeMessage(err, redact)}`);
  }

  if (!res.ok) {
    const rawBody = await res.text().catch(() => "");
    const compact = redact(rawBody.replace(/\s+/g, " ").trim()).slice(0, MAX_ERROR_BODY_LENGTH);
    const detail = compact ? `: ${compact}` : ".";
    throw new Error(`${providerLabel} returned HTTP ${res.status}${detail}`);
  }

  return res;
}

export async function parseJsonResponse<T>(
  res: Response,
  providerLabel: string,
  redact: (text: string) => string,
): Promise<T> {
  const text = await res.text();
  try {
    return JSON.parse(text) as T;
  } catch (err) {
    throw new Error(`${providerLabel} returned invalid JSON: ${sanitizeMessage(err, redact)}`);
  }
}

export function requireCredential(
  credentials: Record<string, string>,
  envName: string,
  providerLabel: string,
): string {
  const value = credentials[envName]?.trim();
  if (!value) {
    throw new Error(`${providerLabel} requires ${envName}.`);
  }
  return value;
}
