from __future__ import annotations

import abc
import asyncio
import datetime
import enum
import logging
from concurrent.futures import ThreadPoolExecutor
from functools import reduce
from typing import Any, Optional, TypedDict
from abc import ABC, abstractmethod

import numpy as np
import pydantic as pd

from server.exception import MetricsReadError
from server.utils.utils import safe_get
from server.recommendation.vertical_rightsizing.models.result import PodsTimeData
from server.recommendation.vertical_rightsizing.models.objects import K8sObjectData
from server.recommendation.vertical_rightsizing.models.config import Config

logger = logging.getLogger("rightsizing")


class BaseMetric(ABC):
    """
    This abstraction is done for a future use.
    Currently we only scrape metrics from Prometheus,
    but in the future we may want to support other metric sources like Datadog, etc.

    TODO: When we want to support other metric sources, we should maybe rethink an interface here.
    """

    @abstractmethod
    async def load_data(
        self, object: K8sObjectData, period: datetime.timedelta, step: datetime.timedelta
    ) -> PodsTimeData:
        pass


class PrometheusSeries(TypedDict):
    metric: dict[str, Any]
    values: list[list[float]]


class QueryType(str, enum.Enum):
    Query = "query"
    QueryRange = "query_range"


class PrometheusMetricData(pd.BaseModel):
    query: str
    start_time: datetime.datetime
    end_time: datetime.datetime
    step: str
    type: QueryType


class PrometheusMetric(BaseMetric):
    """
    Base class for all metric loaders.

    Metric loaders are used to load metrics from a specified source (like Prometheus in this case).

    `query_type`: the type of query to use when querying Prometheus.
    Can be either `QueryType.Query` or `QueryType.QueryRange`.
    By default, `QueryType.Query` is used.

    `filtering`: if multiple metrics with the same name were found, searches for the kubelet metric.
    If not found - returns first one in alphabetical order. Set to False if you want to disable this behavior.

    `pods_batch_size`: if the number of pods is too large for a single query,
        the query is split into multiple sub-queries.
    Each sub-query result is then combined into a single result using the `combine_batches` method.
    You can override this method to change the way the results are combined.
    This parameter specifies the maximum number of pods per query.
    Set to None to disable batching
    """

    query_type: QueryType = QueryType.Query
    filtering: bool = True
    pods_batch_size: Optional[int] = 50
    warning_on_no_data: bool = True

    # Ceiling on (subquery points x pods) for one query, used by
    # `_effective_batch_size` to shrink batches for long-window percentile
    # queries. Purely a cost knob: it changes how the same samples are fetched,
    # never which samples the recommendation sees.
    MAX_SUBQUERY_SAMPLES: int = 200_000

    def __init__(
        self,
        prometheus: Any,
        service_name: str,
        executor: Optional[ThreadPoolExecutor] = None,
        config: Config = None,
    ) -> None:
        self.prometheus = prometheus
        self.service_name = service_name

        self.executor = executor
        self._config = config

        if self.pods_batch_size is not None and self.pods_batch_size <= 0:
            raise ValueError("pods_batch_size must be positive")

    def get_prometheus_cluster_label(self) -> str:
        return " __CLUSTER__ "

    @abc.abstractmethod
    def get_query(self, object: K8sObjectData, duration: str, step: str) -> str:
        """
        This method should be implemented by all subclasses to provide a query string to fetch metrics.

        Args:
        object (K8sObjectData): The object for which metrics need to be fetched.
        duration (str): a string for duration of the query.
        step (str): a string for the step size of the query.

        Returns:
        str: The query string.
        """

        pass

    def _effective_batch_size(
        self,
        query: str,
        duration_str: str,
        step_str: str,
        period: datetime.timedelta,
        step: datetime.timedelta,
    ) -> Optional[int]:
        """
        How many pods to put in one query.

        `pods_batch_size` alone is the wrong bound for the percentile loaders,
        because a subquery re-evaluates its inner expression once per step across
        the whole window: its cost is (window / step) x (series matched), not
        (series matched). A `[14d:75s]` percentile over a 50-pod batch is ~800k
        inner samples on a single Prometheus query goroutine. In production that
        ran past the caller's budget, and because the relay holds a RabbitMQ
        prefetch slot for the whole wait, those queries were also starving the
        same tenant's other requests.

        Splitting further is safe to do purely for cost: every subquery here
        groups `by (container, pod, job)`, so a pod's series is identical
        whichever batch it lands in, and `combine_batches` just merges the
        per-pod results. Prometheus evaluates separate queries concurrently but
        a single query largely serially, so smaller batches convert one long
        query into several shorter parallel ones.

        Loaders whose query has no subquery keep `pods_batch_size` unchanged.
        The check reads the rendered query rather than a per-class flag so a
        loader that grows a subquery later cannot forget to opt in.
        """
        if self.pods_batch_size is None:
            return None

        if f"[{duration_str}:{step_str}]" not in query:
            return self.pods_batch_size

        step_seconds = step.total_seconds()
        if step_seconds <= 0:
            return self.pods_batch_size

        points = max(1, int(period.total_seconds() // step_seconds))
        return max(1, min(self.pods_batch_size, self.MAX_SUBQUERY_SAMPLES // points))

    def _step_to_string(self, step: datetime.timedelta) -> str:
        """
        Converts step in datetime.timedelta format to a string format used by Prometheus.

        Args:
        step (datetime.timedelta): Step size in datetime.timedelta format.

        Returns:
        str: Step size in string format used by Prometheus.
        """
        if step.total_seconds() > 60 * 60 * 24:
            return f"{int(step.total_seconds()) // (60 * 60 * 24)}d"
        return f"{int(step.total_seconds()) // 60}m"

    def _query_prometheus_sync(self, data: PrometheusMetricData) -> list[PrometheusSeries]:
        if data.type == QueryType.QueryRange:
            response = self.prometheus.custom_query_range(
                query=data.query,
                start_time=data.start_time,
                end_time=data.end_time,
                step=data.step,
                strict=True,
            )
            return response
        else:
            # regular query, lighter on preformance
            try:
                response = self.prometheus.custom_query(query=data.query, strict=True)
            except Exception as e:
                # A read failure, so the scan can tell a source that is not answering from a
                # bug of ours. Still a ValueError for any caller that catches that.
                raise MetricsReadError(f"Failed to run query: {data.query}") from e
            results = response
            # format the results to return the same format as custom_query_range
            for result in results:
                if "value" in result:
                    result["values"] = [result.pop("value")]
            return results

    async def query_prometheus(self, data: PrometheusMetricData) -> list[PrometheusSeries]:
        """
        Asynchronous method that queries Prometheus to fetch metrics.

        Args:
        metric (Metric): An instance of the Metric class specifying what metrics to fetch.

        Returns:
        list[dict]: A list of dictionary where each dictionary represents metrics for a pod.
        """

        loop = asyncio.get_running_loop()
        return await loop.run_in_executor(self.executor, lambda: self._query_prometheus_sync(data))

    async def load_data(
        self, object: K8sObjectData, period: datetime.timedelta, step: datetime.timedelta
    ) -> PodsTimeData:
        """
        Asynchronous method that loads metric data for a specific object.

        Args:
        object (K8sObjectData): The object for which metrics need to be loaded.
        period (datetime.timedelta): The time period for which metrics need to be loaded.
        step (datetime.timedelta): The time interval between successive metric values.

        Returns:
        ResourceHistoryData: An instance of the ResourceHistoryData class representing the loaded metrics.
        """

        step_str = f"{round(step.total_seconds())}s"
        duration_str = self._step_to_string(period)

        query = self.get_query(object, duration_str, step_str)
        end_time = datetime.datetime.utcnow().replace(second=0, microsecond=0)
        start_time = end_time - period

        # Here if we split the object into multiple sub-objects, we query each sub-object recursively.
        batch_size = self._effective_batch_size(query, duration_str, step_str, period, step)
        if batch_size is not None and object.pods_count > batch_size:
            results = await asyncio.gather(
                *[
                    self.load_data(splitted_object, period, step)
                    for splitted_object in object.split_into_batches(batch_size)
                ]
            )
            return self.combine_batches(results)

        result = await self.query_prometheus(
            PrometheusMetricData(
                query=query,
                start_time=start_time,
                end_time=end_time,
                step=step_str,
                type=self.query_type,
            )
        )

        if result == []:
            logger.debug(
                f"Empty result for {self.__class__.__name__} metric - "
                f"namespace={object.namespace}, container={object.container}, pods={[p.name for p in object.pods]}"
            )
            return {}

        if self.filtering:
            result = self.filter_prom_jobs_results(result)

        return {
            p: np.array(pod_result["values"], dtype=np.float64)
            for pod_result in result
            if (p := safe_get(pod_result, ["metric", "pod"])) and "values" in pod_result
        }

    # --------------------- Filtering Jobs --------------------- #

    @staticmethod
    def get_target_name(series: PrometheusSeries) -> Optional[str]:
        for label in ["pod", "container", "node"]:
            if (val := safe_get(series, ["metric", label])) is not None:
                return val
        return None

    @staticmethod
    def filter_prom_jobs_results(
        series_list_result: list[PrometheusSeries],
    ) -> list[PrometheusSeries]:
        """
        Because there might be multiple metrics with the same name, we need to filter them out.

        :param series_list_result: list of PrometheusSeries
        """

        if len(series_list_result) == 1:
            return series_list_result

        target_names = {
            PrometheusMetric.get_target_name(series)
            for series in series_list_result
            if PrometheusMetric.get_target_name(series)
        }
        return_list: list[PrometheusSeries] = []

        # takes kubelet job if exists, return first job alphabetically if it doesn't
        for target_name in target_names:
            relevant_series = [
                series for series in series_list_result if PrometheusMetric.get_target_name(series) == target_name
            ]
            relevant_kubelet_metric = [
                series for series in relevant_series if safe_get(series, ["metric", "job"]) == "kubelet"
            ]
            if len(relevant_kubelet_metric) == 1:
                return_list.append(relevant_kubelet_metric[0])
                continue
            sorted_relevant_series = sorted(
                relevant_series, key=lambda s: safe_get(s, ["metric", "job"]) or "", reverse=False
            )
            return_list.append(sorted_relevant_series[0])
        return return_list

    # --------------------- Batching Queries --------------------- #

    def combine_batches(self, results: list[PodsTimeData]) -> PodsTimeData:
        """
        Combines the results of multiple queries into a single result.

        Args:
        results (list[MetricPodData]): A list of query results.

        Returns:
        MetricPodData: A combined result.
        """

        return reduce(lambda x, y: x | y, results, {})
