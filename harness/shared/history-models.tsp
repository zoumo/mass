import "../modules/runtime/session-events.tsp";

namespace MASS.Design;

model HistorySyncProgress {
  /** 已同步 WAL 前缀的最后一个公开 eventId，尚无公开事件时为 null。
   * ID 不表示大小或顺序，也不代表已追平上游。 */
  syncedEventId: string | null;
}

/** Service 与 Store 共用，不在转发中丢失过滤或同步进度。 */
model HistoryQuery {
  /** 按 SessionEvent.type 精确匹配，多个类型之间为 OR；省略表示全部类型。
   * 实时类型无持久记录可返回。 */
  @minItems(1)
  types?: SessionEventType[];

  /** 按条目首次追加顺序。asc 从旧到新，desc 从新到旧。
   * 省略时按正向查询，且不返回 resumeAfter。 */
  order?: "asc" | "desc";

  /** 沿所选方向从游标的排他位置继续。省略时从该方向的第一条开始。
   * 游标绑定 Session、规范化过滤条件和方向，不是 eventId 或时间。 */
  after?: HistoryCursor;

  /** 默认 100；实现若有容量上限，超限明确报错。 */
  @minValue(1)
  limit?: integer = 100;
}

model HistoryPage {
  /** 每个 (sessionId, type, itemId) 的最新完整投影。修订不移动条目。 */
  events: HistoryEvent[];

  /** 本次读取视图沿同方向还有匹配事件时提供。
   * 续页保持 Session、过滤条件和方向不变。 */
  next?: HistoryCursor;

  /** 正向补读游标。用于同一 Session 和过滤条件的 asc 查询，不补发已越过位置的修订。
   * 倒序首屏定位到同一快照的已提交末尾，倒序续页省略。
   * 显式 asc 且存在 next 时定位到本页末尾，否则定位到快照的已提交末尾。
   * 空历史定位到第一条之前。省略 order 时不返回。 */
  resumeAfter?: HistoryCursor;

  /** 本次读取视图中最后同步的公开 eventId，不受类型过滤影响。 */
  syncedEventId: string | null;
}
