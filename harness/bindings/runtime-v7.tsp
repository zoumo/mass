import "../modules/service/models.tsp";
import "../modules/service/observation.tsp";

namespace MASS.Design.RPC.V7;

/** Runtime 的稳定名称引用，不接受字符串简写。 */
model RuntimeRef {
  name: MASS.Design.ResourceName;
}

/** v7 Runtime 请求。固定键精确匹配；配置 JSON 由对应 Runtime 类型校验。 */
interface RuntimeMethods {
  @parameterVisibility(Lifecycle.Create)
  `runtime/create`(...MASS.Design.RuntimeCreate): MASS.Design.Runtime;
  `runtime/get`(runtimeRef: RuntimeRef): MASS.Design.Runtime;
  `runtime/update`(
    runtimeRef: RuntimeRef,
    spec: MASS.Design.RuntimeSpec,
  ): MASS.Design.Runtime;
  `runtime/start`(runtimeRef: RuntimeRef): MASS.Design.Runtime;
  `runtime/stop`(runtimeRef: RuntimeRef): MASS.Design.Runtime;
  `runtime/delete`(runtimeRef: RuntimeRef): null;
  `runtime/list`(
    query?: MASS.Design.RuntimeQuery,
    page?: PageRequest,
  ): Page<MASS.Design.Runtime>;
  `runtime/listModels`(
    runtimeRef: RuntimeRef,
    refresh?: boolean,
  ): MASS.Design.RuntimeModelCatalog;
}
