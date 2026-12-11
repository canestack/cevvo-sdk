import type { GpuSshInfo } from "../types.js";

const VAST_GPU_MAP: Record<string, { names: readonly string[]; minRamMb?: number; maxRamMb?: number }> = {
  "gb200-nvl72": { names: ["GB200 NVL", "GB200_NVL", "GB200"] },
  b300: { names: ["B300"] },
  b200: { names: ["B200"] },
  gh200: { names: ["GH200 SXM", "GH200_SXM", "GH200"] },
  h200: { names: ["H200", "H200 SXM", "H200_SXM", "H200 NVL", "H200_NVL"] },
  "h100-sxm": { names: ["H100 SXM", "H100_SXM"] },
  "h100-pcie": { names: ["H100 PCIE", "H100_PCIE"] },
  "h100-nvl": { names: ["H100 NVL", "H100_NVL"] },
  "a100-80-gb": {
    names: ["A100 SXM4", "A100_SXM4", "A100 PCIE", "A100_PCIE"],
    minRamMb: 75_000,
  },
  "a100-40-gb": {
    names: ["A100 SXM4", "A100_SXM4", "A100 PCIE", "A100_PCIE"],
    maxRamMb: 45_000,
  },
  mi355x: { names: ["MI355X"] },
  mi325x: { names: ["MI325X"] },
  mi300x: { names: ["MI300X"] },
  l40s: { names: ["L40S"] },
  l40: { names: ["L40"] },
  l4: { names: ["L4"] },
  a40: { names: ["A40"] },
  a10g: { names: ["A10G"] },
  a10: { names: ["A10"] },
  "rtx-pro-6000": { names: ["RTX PRO 6000", "RTX_PRO_6000", "RTX PRO 6000 WS", "RTX PRO 6000 S"] },
  "rtx-6000-ada": { names: ["RTX 6000Ada", "RTX_6000Ada", "RTX 6000 Ada"] },
  "rtx-a6000": { names: ["RTX A6000", "RTX_A6000"] },
  "rtx-a5000": { names: ["RTX A5000", "RTX_A5000"] },
  "rtx-a4000": { names: ["RTX A4000", "RTX_A4000"] },
  "rtx-5090": { names: ["RTX 5090", "RTX_5090"] },
  "rtx-4090": { names: ["RTX 4090", "RTX_4090"] },
  "rtx-3090": { names: ["RTX 3090", "RTX_3090"] },
  v100: { names: ["Tesla V100", "V100", "V100S"] },
  t4: { names: ["Tesla T4", "T4"] },
};

export function roundUsd(value: number): number {
  return Math.round(value * 1e6) / 1e6;
}

export function normalizeTokens(raw: string): string {
  return raw.trim().toLowerCase().replace(/[^a-z0-9]+/g, " ").trim();
}

/** Map a Cevvo chip slug or provider hardware label onto a normalized slug to avoid variant collisions. */
export function canonicalChipSlug(raw: string): string | null {
  const s = normalizeTokens(raw);
  if (!s) return null;
  if (/\bgb200\b/.test(s)) return "gb200-nvl72";
  if (/\bb300\b/.test(s)) return "b300";
  if (/\bb200\b/.test(s)) return "b200";
  if (/\bgh200\b/.test(s)) return "gh200";
  if (/\bh200\b/.test(s)) return "h200";
  if (/\bh100\b/.test(s)) {
    if (/\bnvl\b/.test(s)) return "h100-nvl";
    if (/\bpcie\b/.test(s)) return "h100-pcie";
    if (/\bsxm[45]?(?:gdr)?\b/.test(s) || /\b80\s*gb?\s*hbm3\b/.test(s)) return "h100-sxm";
    return "h100";
  }
  if (/\ba100\b/.test(s)) {
    if (/\b40\s*gb?\b/.test(s)) return "a100-40-gb";
    if (/\b80\s*gb?\b/.test(s)) return "a100-80-gb";
    return "a100";
  }
  if (/\bmi355x\b/.test(s)) return "mi355x";
  if (/\bmi325x\b/.test(s)) return "mi325x";
  if (/\bmi300x\b/.test(s)) return "mi300x";
  if (/\bl40s\b/.test(s)) return "l40s";
  if (/\bl40\b/.test(s)) return "l40";
  if (/\bl4\b/.test(s)) return "l4";
  if (/\ba40\b/.test(s)) return "a40";
  if (/\ba10g\b/.test(s)) return "a10g";
  if (/\ba10\b/.test(s)) return "a10";
  if (/\brtx pro 6000\b/.test(s)) return "rtx-pro-6000";
  if (/\b6000\s*ada\b/.test(s)) return "rtx-6000-ada";
  if (/\ba6000\b/.test(s)) return "rtx-a6000";
  if (/\ba5000\b/.test(s)) return "rtx-a5000";
  if (/\ba4000\b/.test(s)) return "rtx-a4000";
  if (/\b5090\b/.test(s)) return "rtx-5090";
  if (/\b4090\b/.test(s)) return "rtx-4090";
  if (/\b3090\b/.test(s)) return "rtx-3090";
  if (/\bv100s?\b/.test(s)) return "v100";
  if (/\bt4\b/.test(s)) return "t4";
  return null;
}

export function matchesChipSlug(
  requestedChip: string,
  candidates: readonly (string | undefined | null)[],
): boolean {
  const reqNorm = normalizeTokens(requestedChip);
  if (!reqNorm) return false;
  const reqCanon = canonicalChipSlug(requestedChip);

  for (const raw of candidates) {
    if (!raw) continue;
    if (normalizeTokens(raw) === reqNorm) return true;
    if (reqCanon !== null && canonicalChipSlug(raw) === reqCanon) return true;
  }
  return false;
}

export function vastGpuQuery(chip: string): {
  names: string[];
  minRamMb?: number;
  maxRamMb?: number;
} {
  const key = canonicalChipSlug(chip) ?? chip.trim().toLowerCase();
  const mapped = VAST_GPU_MAP[key];
  if (mapped) {
    return {
      names: [...mapped.names],
      ...(mapped.minRamMb !== undefined ? { minRamMb: mapped.minRamMb } : {}),
      ...(mapped.maxRamMb !== undefined ? { maxRamMb: mapped.maxRamMb } : {}),
    };
  }
  const spaced = chip.trim().replace(/[-_]+/g, " ").toUpperCase();
  const underscored = spaced.replace(/\s+/g, "_");
  return { names: spaced === underscored ? [spaced] : [spaced, underscored] };
}

export function formatSshInfo(
  user: string,
  host: string,
  port = 22,
  explicitCommand?: string,
): GpuSshInfo {
  const cleanUser = user.trim();
  const cleanHost = host.trim();
  const cleanPort = Number.isFinite(port) && port > 0 ? Math.trunc(port) : 22;
  const command =
    explicitCommand?.trim() ||
    (cleanPort === 22
      ? `ssh ${cleanUser}@${cleanHost}`
      : `ssh -p ${cleanPort} ${cleanUser}@${cleanHost}`);
  return {
    host: cleanHost,
    port: cleanPort,
    user: cleanUser,
    command,
  };
}

/** Normalize an OpenSSH public key to its algorithm and base64 payload for deduplication. */
export function normalizeSshPublicKey(publicKey: string): string {
  const parts = publicKey.trim().split(/\s+/);
  return parts.length >= 2 ? `${parts[0]} ${parts[1]}` : publicKey.trim();
}
