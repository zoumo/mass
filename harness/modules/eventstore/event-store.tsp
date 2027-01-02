import "../../shared/history-models.tsp";

namespace MASS.Design;

model InputJournalPayload {
  request: AgentSDK.UserSubmitRequest;
  nativeId: string;
  generation: uint64;
  result?: InputJournalResult;
  submitted?: AgentSDK.InputSubmittedFact;
  errorCode?: string;
  errorReason?: string;
}

/** 既有私有记录保存 SDK 回执结构的字段名。空串或 null 表示未知，不作为未应用。 */
model InputJournalResult {
  Submission: string;
  Result: AgentSDK.InputResult | "";
  Acceptance: {
    Sent: boolean | null;
    NativeAccepted: boolean | null;
    NativeRecorded: boolean | null;
  };
}

/** 持久输入意图及结算；按内部 Session 与请求 ID 为 prompt 去重，只在私有 WAL，不能作为公开 SessionEvent。 */
model InputJournalRecord extends HistoryItemEvent<
  "input.intent",
  InputJournalPayload
> {
  replay?: never;
}

model DurableAppendReceipt {
  /** 已持久的 WAL 末尾 ID，可指向私有记录。 */
  lastCommittedEventId: string;
}

model LiveAppendReceipt {
  /** 本批新写入的 eventId 集合，发布顺序取原批次。 */
  writtenEventIds: string[];
}

/** 按全局 sessionId 保存和读取历史。
 * 文件保存完整权威记录，SQLite 保存可重建的完整查询副本。 */
interface EventStore {
  /** 按输入顺序追加同一 Session 的非空批次，保留原 eventId 与 time。
   * 成功表示该批通过 WAL 持久化屏障，返回最后已落盘的 eventId。SQLite 由后台追赶。
   * 同一 sessionId/eventId 的相同事件可幂等重试，冲突内容报错。
   * 出错时保留原事件和 ID，按原批重试。 */
  append(
    sessionId: string,
    @minItems(1) events: (HistoryEvent | InputJournalRecord)[],
  ): DurableAppendReceipt | OperationError;

  /** 使用同一 WAL 和幂等规则。整批写入成功后返回新增 ID，耐久性由后台刷盘结算。
   * 输入意图、规范用户消息与覆盖缺口不经此路径提前发布。 */
  appendLive(sessionId: string, @minItems(1) events: HistoryEvent[]):
    | LiveAppendReceipt
    | OperationError;

  /** 结算该 Session 调用时已写入的 WAL 前缀。SQLite 继续独立追赶。 */
  flushHistory(sessionId: string): void | OperationError;

  /** 按 query.order 正向或倒序读取条目首次出现的位置，以不透明游标分页。
   * 每个 (sessionId, type, itemId) 只返回已投影的最新完整事件。
   * syncedEventId 和 resumeAfter 与事件页来自同一快照。
   * syncedEventId 不是排序键或分页位置，空页不表示已追平实时数据。
   * 按 query.types 过滤 SessionEvent.type，不改变全会话同步进度。
   * 查询只包含同一快照已投影的持久前缀。 */
  list(sessionId: string, query?: HistoryQuery): HistoryPage | OperationError;

  /** 返回 SQLite 已消费的公开 WAL 末尾 eventId；私有记录不前移该进度。 */
  getSyncProgress(sessionId: string): HistorySyncProgress | OperationError;
}
