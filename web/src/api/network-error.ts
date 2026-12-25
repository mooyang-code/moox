/** 浏览器没有收到任何响应（连接被拒、被重置、TLS 校验失败等）时的提示：这类失败最常见的原因是浏览器不信任管理台的 HTTPS 证书。 */
export const NETWORK_ERROR_MESSAGE =
  "无法连接管理台。请检查网络；如果浏览器提示证书不安全，请先安装管理台的根证书（登录页或“密钥管理”页的“HTTPS 根证书”），然后彻底重启浏览器";

/** 超时的英文原文：网关转发或服务内部的（i/o timeout、context deadline exceeded），浏览器自己等超时的（timeout of 30000ms exceeded）。 */
const TIMEOUT_TEXT = /i\/o timeout|context deadline exceeded|deadline_exceeded|timeout of \d+ms exceeded/i;

/** 服务返回的超时错误换成一句中文，其余原样返回。 */
export function explainTimeout(message: string): string {
  return TIMEOUT_TEXT.test(message) ? "服务响应超时，请稍后重试" : message;
}

/** 请求没有拿到响应（axios 的 ERR_NETWORK / “Network Error”），区别于服务端返回了错误。 */
export function isNetworkFailure(error: unknown): boolean {
  const failure = error as { response?: unknown; code?: unknown; message?: unknown } | null;
  if (!failure || failure.response) return false;
  return failure.code === "ERR_NETWORK" || failure.message === "Network Error";
}

/**
 * 请求通道的错误提示文案。网络层失败换成可操作的中文提示，并把原错误对象的 message 一并改写：
 * 调用方随后在自己的 catch 里展示 error.message 时，说的是同一句话（相同文案的提示只会显示一条）。
 */
export function explainTransportError(error: unknown, fallback: string): string {
  if (isNetworkFailure(error)) {
    try {
      (error as { message: string }).message = NETWORK_ERROR_MESSAGE;
    } catch {
      // 只读的错误对象不改写，提示文案仍然是友好的
    }
    return NETWORK_ERROR_MESSAGE;
  }
  // 只有 HTTP 状态、没有业务说明：axios 给的是 “Request failed with status code 502”
  const status = (error as { response?: { status?: number } } | null)?.response?.status;
  if (status && status >= 500) return `服务暂时不可用（HTTP ${status}），请稍后重试`;
  if (status) return `${fallback}（HTTP ${status}）`;
  return (error as { message?: string } | null)?.message || fallback;
}
