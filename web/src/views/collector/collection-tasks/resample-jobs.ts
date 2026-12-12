import { addDays, formatInstant, msToWallClock, wallClockToMs } from "@/utils/time-zone";
import type { ResampleJob } from "@/api/collector";
import { barSeconds, formatBar, parseBar } from "@/utils/frequency";
import { hasInt64 } from "@/utils/int64";

const MINUTES_PER_DAY = 24 * 60;

/** 1m～1d 固定整分钟基础周期的分钟数；30s、1w、1mo 与非法值返回 0。 */
function barPeriodMinutes(base: string): number {
  const seconds = barSeconds(base);
  if (seconds < 60 || seconds > MINUTES_PER_DAY * 60 || seconds % 60 !== 0) return 0;
  return seconds / 60;
}

export const RESAMPLE_JOB_STATUS_LABELS: Record<string, string> = {
  queued: "排队中",
  running: "运行中",
  succeeded: "已完成",
  failed: "失败",
  cancelled: "已取消"
};

export function resampleJobStatusLabel(status: string): string {
  return RESAMPLE_JOB_STATUS_LABELS[status] || status || "-";
}

export function resampleJobStatusColor(status: string): string {
  if (status === "succeeded") return "green";
  if (status === "failed") return "red";
  if (status === "cancelled") return "gray";
  return "arcoblue";
}

/** 作业还会继续推进（排队、运行），可以取消、需要轮询。 */
export function isActiveResampleJob(status: string): boolean {
  return status === "queued" || status === "running";
}

export function resampleJobOriginLabel(origin: string): string {
  return origin === "source_backfill" ? "补采触发" : "手动";
}

/** 进度百分比：已完成桶数 / 总桶数；总数未知（排队中）时为 0，已完成固定 100。 */
export function resampleJobProgress(job: Pick<ResampleJob, "status" | "total_buckets" | "done_buckets">): number {
  if (job.status === "succeeded") return 100;
  const total = Number(job.total_buckets || 0);
  if (total <= 0) return 0;
  return Math.min(100, Math.floor((Number(job.done_buckets || 0) / total) * 100));
}

/** 把基础目标频率与偏移分钟数拼成唯一规范写法（偏移 0 不带 @，整小时偏移写成 h，如 4h + 120 → 4h@2h）。 */
export function composeTargetBar(baseFrequency: string, offsetMinutes?: number | null): string {
  const trimmed = baseFrequency.trim();
  if (!trimmed) return "";
  if (trimmed.includes("@")) {
    return parseBar(trimmed)?.canonical ?? trimmed;
  }
  const canonicalBase = parseBar(trimmed)?.base ?? trimmed;
  const offset = offsetMinutes ?? 0;
  if (!offset) return canonicalBase;
  if (Number.isInteger(offset) && offset > 0) {
    return parseBar(`${canonicalBase}@${offset}m`)?.canonical ?? `${canonicalBase}@${offset}m`;
  }
  return `${canonicalBase}@${offset}m`;
}

export interface ResampleOffsetValidationInput {
  targetFrequency: string;
  offsetMinutes?: number | null;
  sourceFrequency?: string;
  alignment?: string;
}

/**
 * 合成任务偏移的即时校验提示（按执行计划 3.1 规则）：
 * - 偏移须为非负整数分钟；
 * - 交易时段市场（session）不支持 K 线偏移；
 * - 仅日内整分钟周期（1m～12h）支持偏移，且偏移须小于目标周期；
 * - 目标周期须长于源周期且为其整数倍，且 (目标偏移 - 源偏移) % 源周期 == 0。
 * 无错误时返回空串。
 */
export function resampleOffsetError(input: ResampleOffsetValidationInput): string {
  const rawTarget = input.targetFrequency.trim();
  const hasAt = rawTarget.includes("@");
  const rawOffset = input.offsetMinutes ?? 0;

  if (hasAt && rawOffset !== 0) {
    return "目标频率已包含偏移写法，请将偏移输入框保持为 0";
  }
  if (!hasAt && (!Number.isFinite(rawOffset) || !Number.isInteger(rawOffset) || rawOffset < 0)) {
    return "偏移必须是非负整数（分钟）";
  }

  let targetBase = "";
  let targetOffset = 0;

  if (hasAt) {
    const parsed = parseBar(rawTarget);
    if (!parsed) {
      const atIdx = rawTarget.indexOf("@");
      const basePart = rawTarget.slice(0, atIdx).trim();
      const baseParsed = parseBar(basePart);
      if (baseParsed && baseParsed.offsetMinutes === 0) {
        const baseMinutes = barPeriodMinutes(baseParsed.base);
        if (baseMinutes <= 0 || baseMinutes >= MINUTES_PER_DAY) {
          return `周期 ${baseParsed.base} 不支持 K 线偏移（仅支持 1m～12h 日内周期）`;
        }
        return `偏移必须小于目标周期 ${baseParsed.base}（${baseMinutes} 分）且为整分钟`;
      }
      return "目标频率或偏移格式无效，例如 1h@15m";
    }
    targetBase = parsed.base;
    targetOffset = parsed.offsetMinutes;
  } else {
    targetOffset = rawOffset;
    const baseParsed = rawTarget ? parseBar(rawTarget) : undefined;
    if (rawTarget && !baseParsed) {
      return `目标基础周期 ${rawTarget} 格式无效，例如 45m、1h、4h、1d`;
    }
    targetBase = baseParsed ? baseParsed.base : "";
  }

  if (targetOffset > 0 && input.alignment === "session") {
    return "交易时段市场不支持 K 线偏移";
  }

  if (targetBase && targetOffset > 0) {
    const targetMinutes = barPeriodMinutes(targetBase);
    if (targetMinutes <= 0 || targetMinutes >= MINUTES_PER_DAY) {
      return `周期 ${targetBase} 不支持 K 线偏移（仅支持 1m～12h 日内周期）`;
    }
    if (targetOffset >= targetMinutes) {
      return `偏移 ${targetOffset} 分必须小于目标周期 ${targetBase}（${targetMinutes} 分）`;
    }
  }

  const rawSource = (input.sourceFrequency || "").trim();
  const sourceBar = rawSource ? parseBar(rawSource) : undefined;
  const sourceMinutes = sourceBar ? barPeriodMinutes(sourceBar.base) : 0;
  if (sourceBar && sourceMinutes > 0) {
    if (targetBase) {
      const targetMinutes = barPeriodMinutes(targetBase);
      if (targetMinutes > 0) {
        if (targetMinutes <= sourceMinutes) {
          return `目标周期 ${targetBase} 必须大于源周期 ${sourceBar.base}`;
        }
        if (targetMinutes % sourceMinutes !== 0) {
          return `目标周期 ${targetBase} 不是源周期 ${sourceBar.base} 的整数倍`;
        }
      }
    }
    if (targetOffset > 0 || Boolean(targetBase)) {
      if ((targetOffset - sourceBar.offsetMinutes) % sourceMinutes !== 0) {
        if (sourceBar.offsetMinutes === 0) {
          return `偏移 ${targetOffset} 分不是源周期 ${sourceBar.base} 的整数倍`;
        }
        return `目标偏移 ${targetOffset} 分与源偏移 ${sourceBar.offsetMinutes} 分之差不是源周期 ${sourceBar.base} 的整数倍`;
      }
    }
  }

  return "";
}

/**
 * 候选源任务是否能合成目标频率：目标必须比源周期长且是它的整数倍，并且满足偏移同余
 * (目标偏移 - 源偏移) % 源周期 == 0。
 * 目标频率还没填或无法解析时不置灰（交给后端的预览校验）；返回置灰原因，可用时返回空串。
 */
export function sourceCandidateReason(sourceFrequency: string, targetFrequency: string): string {
  const rawSource = sourceFrequency.trim();
  const rawTarget = targetFrequency.trim();
  const sourceBar = rawSource ? parseBar(rawSource) : undefined;
  const sourceMinutes = sourceBar ? barPeriodMinutes(sourceBar.base) : 0;
  if (!sourceMinutes || !sourceBar) return rawSource ? `源周期 ${formatBar(rawSource)} 不是 1m～1d 的固定周期` : "";
  if (!rawTarget) return "";
  const targetBar = parseBar(rawTarget);
  const targetMinutes = targetBar ? barPeriodMinutes(targetBar.base) : 0;
  if (!targetBar || !targetMinutes) return "";
  if (targetMinutes <= sourceMinutes) {
    return `目标频率 ${formatBar(targetBar.canonical)} 必须长于源周期 ${formatBar(sourceBar.canonical)}`;
  }
  if (targetMinutes % sourceMinutes !== 0) {
    return `目标频率 ${formatBar(targetBar.canonical)} 不是源周期 ${formatBar(sourceBar.canonical)} 的整数倍`;
  }
  if ((targetBar.offsetMinutes - sourceBar.offsetMinutes) % sourceMinutes !== 0) {
    if (sourceBar.offsetMinutes === 0) {
      return `偏移 ${targetBar.offsetMinutes} 分不是源周期 ${sourceBar.base} 的整数倍`;
    }
    return `目标偏移 ${targetBar.offsetMinutes} 分与源偏移 ${sourceBar.offsetMinutes} 分之差不是源周期 ${sourceBar.base} 的整数倍`;
  }
  return "";
}

/** 过滤预览给出的可选目标周期：只保留合法、比源周期长且满足偏移同余条件的候选项。 */
export function filterResampleFrequencyHints(sourceFrequency: string, allowedFrequencies?: readonly string[]): string[] {
  if (!allowedFrequencies?.length) return [];
  const rawSource = sourceFrequency.trim();
  const sourceBar = rawSource ? parseBar(rawSource) : undefined;
  const sourceSeconds = sourceBar ? barSeconds(sourceBar.canonical) : 0;
  return allowedFrequencies.filter(item => {
    const candidate = parseBar(item);
    if (!candidate) return false;
    if (sourceSeconds > 0 && barSeconds(candidate.canonical) <= sourceSeconds) return false;
    if (sourceBar && sourceCandidateReason(sourceBar.canonical, candidate.canonical)) return false;
    return true;
  });
}

/** 源数据集保留期受限时的提示文案；无限制或未知（0/空）时返回空串。 */
export function resampleEarliestNotice(earliestResampleAt: string | undefined, zone: string): string {
  if (!hasInt64(earliestResampleAt)) return "";
  const text = formatInstant(earliestResampleAt, zone, "minute");
  return text === "—" ? "" : `受源数据集保留期限制，目标最早只能合成到 ${text}`;
}

/** 提交作业的 request_id：每次提交生成新的；重复点击同一个表单状态不会重复建作业。 */
export function newResampleRequestId(random: () => number = Math.random): string {
  let text = "";
  for (let i = 0; i < 16; i += 1) text += Math.floor(random() * 16).toString(16);
  return `ui-${text}`;
}

/** 默认范围：最近 3 天，按空间时区的零点对齐，结束时间是今天零点。返回 [起, 止) 两个毫秒时刻。 */
export function defaultResampleRange(zone: string, now = Date.now()): [number, number] {
  const today = msToWallClock(now, zone, "date");
  return [wallClockToMs(addDays(today, -3), zone)!, wallClockToMs(today, zone)!];
}

/** 校验提交范围：返回错误文案，通过时返回空串。 */
export function validateResampleRange(range: [number, number] | null): string {
  if (!range) return "请选择起止时间";
  if (range[1] <= range[0]) return "结束时间必须晚于起始时间";
  return "";
}

/** 标的输入（逗号、空格或换行分隔）转标的列表；空表示全部标的。 */
export function parseSubjectInput(raw: string): string[] {
  return [
    ...new Set(
      String(raw || "")
        .split(/[\s,，;；]+/)
        .map(item => item.trim())
        .filter(Boolean)
    )
  ];
}
