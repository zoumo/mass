import "../service/models.tsp";

namespace MASS.Design;

/** 面向一种资源类型的元数据存储；不执行业务校验或 Agent 操作；当前不提供 JSON Patch。
 * 由配置选择唯一权威后端，默认 SQLite，可选文件；返回值均为资源快照。 */
interface MetaStore<Resource extends {}, Query extends {}, ListResult> {
  /** 名称或 Session 原生 ID 冲突则失败。生成 uid、createdAt、resourceVersion，初始化 generation=1。
   * 输入包含完整初始 spec/status，系统维护的只读 metadata 不接受调用方赋值。 */
  @parameterVisibility(Lifecycle.Create)
  create(resource: Resource): Resource | OperationError;

  /** 在本资源类型内按 namespace/name 查询；不存在则报错。 */
  get(`namespace`: NamespaceName | "", name: ResourceName):
    | Resource
    | OperationError;

  /** 省略条件时查询全部资源；筛选与分页由具体资源查询合同决定。 */
  list(query?: Query): ListResult | OperationError;

  /** 完整替换资源；以 metadata.resourceVersion 原子检查并发冲突，不存在则报错。
   * namespace/name、uid、createdAt 和 Session 原生 ID 不可修改。generation 由 Store 维护。
   * 持久内容变化生成新 resourceVersion，只有 spec 变化递增 generation，比较时忽略 Session 的 archived。
   * 版本有效且持久内容相同时返回原快照和版本。 */
  update(resource: Resource): Resource | OperationError;

  /** 原子比较预期 resourceVersion 并删除；版本不符则冲突且不修改。
   * 对 Session，只允许删除未完成的内部导入占位。
   * 运行资源释放及引用检查由 Service 协调，不在本方法中调用 RuntimeCore。
   * 资源不存在时返回未找到。 */
  delete(
    `namespace`: NamespaceName | "",
    name: ResourceName,
    resourceVersion: string,
  ): void | OperationError;
}

/** Runtime namespace 必须为空。 */
interface RuntimeMetaStore extends MetaStore<Runtime, RuntimeQuery, Runtime[]> {
  listPage(query?: RuntimeQuery, page?: PageRequest):
    | Page<Runtime>
    | OperationError;
}

/** Session namespace 必须非空，列表允许跨 namespace 并保留分页。
 * 内部读写和列表快照还保留私有恢复记录（含跨验的输入 WAL 锚点），不经公开 Session 类型序列化。 */
interface SessionMetaStore
  extends MetaStore<Session, SessionMetaQuery, Page<Session>> {
  /** 仅按当前原生 ID 精确查询；不回退到 UID、名称或历史目标。 */
  getByNativeSessionId(sessionId: string): Session | OperationError;
}

/** 内部列表按全局 Session UID（持久 payload 内的 sessionId）筛选。
 * 省略 archive 等同 all，覆盖两种归档标记。 */
model SessionMetaQuery extends SessionQuery {
  sessionId?: string;

  /** 可见目录在分页前排除内部导入占位；启动校正仍可查询内部记录。 */
  publishedOnly?: boolean;
}
