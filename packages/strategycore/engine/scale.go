package engine

// reasonScaleInvalid 是仓位系数无效（NaN、无穷或求值出错）的缺数原因：系数无效的标的按缺数处理。
const reasonScaleInvalid = "scale_invalid"

// scaleDigits 是仓位系数换成定点数时保留的小数位数：浮点系数的二进制尾数不进入目标权重。
const scaleDigits = 12
