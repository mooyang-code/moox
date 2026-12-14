import { operatorActionTypeLabels, type OperatorAction, type OperatorActionType } from "@/api/trade";

export type ActionTone = "ok" | "warn" | "bad" | "run";

export const operatorActionTypeOptions = (Object.keys(operatorActionTypeLabels) as OperatorActionType[]).map(value => ({
  value,
  label: operatorActionTypeLabels[value]
}));

/** 类型的中文名；后端新增了类型而前端还没跟上时，原样显示。 */
export function operatorActionTypeText(type: string): string {
  return operatorActionTypeLabels[type as OperatorActionType] ?? (type || "未知");
}

export function operatorActionTone(status: string): ActionTone {
  switch (status) {
    case "COMPLETED":
      return "ok";
    case "PARTIAL":
      return "warn";
    case "FAILED":
      return "bad";
    default:
      return "run";
  }
}

/** 操作结果只提示结构化字段 unblocked：下架清仓因标的被解除禁止而提前结束。 */
export function operatorActionHint(action: OperatorAction): string {
  return action.result?.unblocked === true ? "标的已解除禁止，清仓提前结束" : "";
}
