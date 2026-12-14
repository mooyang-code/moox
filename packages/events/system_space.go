package events

// SystemSpaceID 是“不属于任何市场”的范围标签：不属于市场的事件（目前只有标的下架通知）的信封空间，
// 以及 Monitor 里与市场无关的检查和告警（主机、组件、关注项等）都归在它下面。它不是 Storage 里的空间。
const SystemSpaceID = "mooxsys"
