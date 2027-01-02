import "../events/observation.tsp";
import "../../shared/models.tsp";

namespace MASS.Design;

/** 当前方法的不透明游标，绑定过滤条件；不得跨方法混用。 */
alias PageCursor = string;

model PageRequest {
  /** 非空排他游标，绑定除 limit 外的查询条件。 */
  after?: PageCursor;

  /** 默认 100；实现若有容量上限，超限明确报错，不静默截断请求值。 */
  @minValue(1)
  limit?: integer = 100;
}
