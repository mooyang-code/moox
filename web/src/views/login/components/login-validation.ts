/** 原生部署初始化允许的密码长度上限（字节，bcrypt 的输入上限），登录页必须与之一致，否则已部署的控制台无法通过页面登录。 */
export const PASSWORD_MAX_BYTES = 72;

/** 密码只校验非空与字节长度上限；字符集不限制（初始化允许符号与非 ASCII 字符）。返回错误文案，合法时返回 null。 */
export function validatePasswordInput(value: string): string | null {
  if (!value || value.trim().length === 0) return "请输入密码";
  if (value.includes("\u0000")) return "密码不能包含空字符";
  if (new TextEncoder().encode(value).length > PASSWORD_MAX_BYTES) return `密码长度不能超过 ${PASSWORD_MAX_BYTES} 个字节`;
  return null;
}

/** 账号与首次录入页写进 moox.toml 的规则一致：非空、不超过 512 字节、不含控制字符与换行。返回错误文案，合法时返回 null。 */
export const USERNAME_MAX_BYTES = 512;

export function validateUsernameInput(value: string): string | null {
  if (!value || value.trim().length === 0) return "请输入账号";
  if (new TextEncoder().encode(value).length > USERNAME_MAX_BYTES) return `账号长度不能超过 ${USERNAME_MAX_BYTES} 个字节`;
  if (/[\u0000-\u001f\u007f]/.test(value)) return "账号不能包含控制字符或换行";
  return null;
}
