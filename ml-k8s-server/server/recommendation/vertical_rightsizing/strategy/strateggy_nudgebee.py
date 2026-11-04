import textwrap
from datetime import datetime
import numpy as np
import pydantic as pd
from typing import Dict, List, Tuple, Union

from server.recommendation.vertical_rightsizing.strategy.strategies import (
    BaseStrategy,
    K8sObjectData,
    MetricsPodData,
    ResourceRecommendation,
    ResourceType,
    RunResult,
    StrategySettings,
)
from server.recommendation.vertical_rightsizing.metrics.cpu import (
    CPUAmountLoader,
    PercentileCPULoader,
)

from server.recommendation.vertical_rightsizing.metrics.memory import (
    MaxMemoryLoader,
    MaxUsageMemoryLoader,
    MemoryAmountLoader,
    MaxOOMKilledMemoryLoader,
)

from server.recommendation.vertical_rightsizing.models.objects import HPAData
from server.recommendation.vertical_rightsizing.models.result import PodsTimeData


from server.recommendation.vertical_rightsizing.metrics.base import PrometheusMetric


class NudgebeeStrategySettings(StrategySettings):
    cpu_percentile: float = pd.Field(99, gt=0, le=100, description="The percentile to use for the CPU recommendation.")
    cpu_percentile_99: float = pd.Field(
        99, gt=0, le=100, description="The percentile to use for the CPU recommendation."
    )
    cpu_percentile_97: float = pd.Field(
        97, gt=0, le=100, description="The percentile to use for the CPU recommendation."
    )
    cpu_percentile_95: float = pd.Field(
        95, gt=0, le=100, description="The percentile to use for the CPU recommendation."
    )
    cpu_percentile_92: float = pd.Field(
        92, gt=0, le=100, description="The percentile to use for the CPU recommendation."
    )

    memory_buffer_percentage: float = pd.Field(
        15, gt=0, description="The percentage of added buffer to the peak memory usage for memory recommendation."
    )
    points_required: int = pd.Field(
        50, ge=1, description="The number of data points required to make a recommendation for a resource."
    )
    use_oomkill_data: bool = pd.Field(
        True,
        description="Whether to bump the memory when OOMKills are detected (experimental).",
    )
    oom_memory_buffer_percentage: float = pd.Field(
        25, gt=0, description="What percentage to increase the memory when there are OOMKill events."
    )
    memory_limit_buffer_percentage: float = pd.Field(
        15,
        gt=0,
        description="The percentage of added buffer over the cgroup memory high-water mark for the memory limit.",
    )
    allow_hpa: bool = pd.Field(
        True,
        description="Whether to calculate recommendations even when there is an HPA scaler defined on that resource.",
    )

    def calculate_memory_proposal(self, data: PodsTimeData, max_oomkill: float = 0) -> Tuple[float, float]:
        """Returns (peak memory usage observed, peak with the configured buffer applied).

        NaN-tolerant for the same reason as `_max_usage_high_water`: Prometheus serialises a
        scrape gap as "NaN", and one such sample would otherwise propagate through np.max and
        void the whole memory recommendation - including the high-water floor, since
        `max(NaN, floor)` is NaN. A pod with nothing but NaN contributes nothing; a workload
        with no usable pod left still yields NaN, which the caller reads as "no recommendation".
        """
        data_ = [
            float(np.nanmax(values[:, 1]))
            for values in data.values()
            if len(values) > 0 and not np.isnan(values[:, 1]).all()
        ]
        if len(data_) == 0:
            return float("NaN"), float("NaN")

        peak = max(data_)
        return peak, max(
            peak * (1 + self.memory_buffer_percentage / 100),
            max_oomkill * (1 + self.oom_memory_buffer_percentage / 100),
        )

    def calculate_cpu_proposal(self, data: Dict[str, PodsTimeData]) -> Dict[str, float]:
        result = {}
        for percentile_name, per_data in data.items():
            # Ignore scrape gaps so one unavailable pod cannot hide valid CPU data.
            data_ = [
                float(np.nanmax(values[:, 1]))
                for values in per_data.values()
                if len(values) > 0 and not np.isnan(values[:, 1]).all()
            ]
            if len(data_) == 0:
                result[percentile_name] = float("NaN")
                continue

            result[percentile_name] = max(data_)
        return result


def held_by_hpa_info(hpa: HPAData, resource: str, target: float) -> str:
    return f"Autoscaled by HPA {hpa.name} on {resource} at {target:g}%: left unchanged so its scaling point holds"


class NudgebeeStrategy(BaseStrategy[NudgebeeStrategySettings]):
    """
    CPU request: {cpu_percentile}% percentile, limit: unset
    Memory request: max + {memory_buffer_percentage}%
    Memory limit: max(request, cgroup high-water + {memory_limit_buffer_percentage}%)
    History: {history_duration} hours
    Step: {timeframe_duration} minutes

    This strategy does not work with objects with HPA defined (Horizontal Pod Autoscaler).
    If HPA is defined for CPU or Memory, the strategy will return "?" for that resource.

    See VERTICAL_RIGHTSIZING.md for why the memory limit is derived from the cgroup high-water
    mark rather than from the sampled working-set peak the request uses.
    """

    display_name = "nudgebee"
    rich_console = False

    @property
    def description(self):
        s = textwrap.dedent(
            """
            CPU request: {cpu_percentile}% percentile, limit: unset
            Memory request: max + {memory_buffer_percentage}%
            Memory limit: max(request, cgroup high-water + {memory_limit_buffer_percentage}%)
            History: {history_duration} hours
            Step: {timeframe_duration} minutes

            All parameters can be customized, for example:
                cpu_percentile=90, memory_buffer_percentage=15,
                history_duration=24, timeframe_duration=0.5
            """.format(
                cpu_percentile=self.settings.cpu_percentile,
                memory_buffer_percentage=self.settings.memory_buffer_percentage,
                memory_limit_buffer_percentage=self.settings.memory_limit_buffer_percentage,
                history_duration=self.settings.history_duration,
                timeframe_duration=self.settings.timeframe_duration,
            )
        )
        return s

    @property
    def metrics(self) -> Union[list[type[PrometheusMetric]], dict[str, list[type[PrometheusMetric]]]]:
        metrics = {
            "cpu_percentile_97": PercentileCPULoader(self.settings.cpu_percentile_97),
            "cpu_percentile_95": PercentileCPULoader(self.settings.cpu_percentile_95),
            "cpu_percentile_99": PercentileCPULoader(self.settings.cpu_percentile_99),
            "cpu_percentile_92": PercentileCPULoader(self.settings.cpu_percentile_92),
            "MaxMemoryLoader": MaxMemoryLoader,
            "MaxUsageMemoryLoader": MaxUsageMemoryLoader,
            "CPUAmountLoader": CPUAmountLoader,
            "MemoryAmountLoader": MemoryAmountLoader,
        }
        if self.settings.use_oomkill_data:
            metrics["MaxOOMKilledMemoryLoader"] = MaxOOMKilledMemoryLoader
        return metrics

    def __calculate_cpu_proposal(
        self, history_data: MetricsPodData, object_data: K8sObjectData
    ) -> ResourceRecommendation:
        data = {
            "cpu_percentile_97": history_data["cpu_percentile_97"],
            "cpu_percentile_95": history_data["cpu_percentile_95"],
            "cpu_percentile_99": history_data["cpu_percentile_99"],
            "cpu_percentile_92": history_data["cpu_percentile_92"],
        }

        if len(data["cpu_percentile_99"]) == 0:
            return ResourceRecommendation.undefined(info="No data")

        data_count = {pod: values[0, 1] for pod, values in history_data["CPUAmountLoader"].items()}
        # Here we filter out pods from calculation that have less than `points_required` data points
        filtered_data = {}
        for percentile, percentile_data in data.items():
            filt_data = {
                pod: values
                for pod, values in percentile_data.items()
                if data_count.get(pod, 0) >= self.settings.points_required
                or (object_data.kind == "Job" or object_data.kind == "CronJob")
            }
            filtered_data[percentile] = filt_data
            if len(filt_data) == 0:
                return ResourceRecommendation.undefined(info="Not enough data")

            if (
                object_data.hpa is not None
                and object_data.hpa.target_cpu_utilization_percentage is not None
                and not self.settings.allow_hpa
            ):
                return ResourceRecommendation.undefined(
                    info=held_by_hpa_info(object_data.hpa, "CPU", object_data.hpa.target_cpu_utilization_percentage)
                )

        cpu_usage = self.settings.calculate_cpu_proposal(filtered_data)

        return ResourceRecommendation(request=cpu_usage["cpu_percentile_99"], limit=None, config=cpu_usage)

    def _extract_oom_details(self, history_data: MetricsPodData) -> Dict:
        """
        Extract detailed OOM kill event information from history data.

        Returns a dictionary with:
        - oomkill_detected: bool
        - oom_event_count: int (number of pods affected by OOM)
        - oom_affected_pods: list of pod names that experienced OOM
        - oom_memory_limit_at_kill: memory limit in bytes when OOM occurred
        - oom_last_seen_timestamp: ISO timestamp of the OOM data point (approximate)
        """
        oom_details: Dict = {
            "oomkill_detected": False,
            "oom_event_count": 0,
            "oom_affected_pods": [],
            "oom_memory_limit_at_kill": None,
            "oom_last_seen_timestamp": None,
        }

        if not self.settings.use_oomkill_data:
            return oom_details

        max_oomkill_data = history_data.get("MaxOOMKilledMemoryLoader", {})

        if len(max_oomkill_data) == 0:
            return oom_details

        # Extract information from MaxOOMKilledMemoryLoader
        # Data format: dict[pod_name, numpy array of shape (N, 2) where each row is [timestamp, value]]
        affected_pods: List[str] = []
        max_memory_limit = 0.0
        latest_timestamp = 0.0

        for pod_name, values in max_oomkill_data.items():
            if len(values) > 0:
                # values[0] is the first (and typically only) data point: [timestamp, memory_limit]
                timestamp, memory_limit = float(values[0, 0]), float(values[0, 1])
                if memory_limit > 0:
                    affected_pods.append(pod_name)
                    max_memory_limit = max(max_memory_limit, memory_limit)
                    latest_timestamp = max(latest_timestamp, timestamp)

        if max_memory_limit == 0:
            return oom_details

        oom_details["oomkill_detected"] = True
        oom_details["oom_event_count"] = len(affected_pods)
        oom_details["oom_affected_pods"] = affected_pods
        oom_details["oom_memory_limit_at_kill"] = max_memory_limit

        if latest_timestamp > 0:
            oom_details["oom_last_seen_timestamp"] = datetime.utcfromtimestamp(latest_timestamp).isoformat() + "Z"

        return oom_details

    def __calculate_memory_proposal(
        self, history_data: MetricsPodData, object_data: K8sObjectData
    ) -> ResourceRecommendation:
        data = history_data["MaxMemoryLoader"]

        if len(data) == 0:
            return ResourceRecommendation.undefined(info="No data")

        # Extract detailed OOM information
        oom_details = self._extract_oom_details(history_data)

        # Get max OOM kill value for memory calculation
        max_oomkill_value = 0.0
        if self.settings.use_oomkill_data:
            max_oomkill_data = history_data.get("MaxOOMKilledMemoryLoader", {})
            if len(max_oomkill_data) > 0:
                max_oomkill_value = float(np.max([values[0, 1] for values in max_oomkill_data.values()]))

        data_count = {pod: values[0, 1] for pod, values in history_data["MemoryAmountLoader"].items()}
        # Here we filter out pods from calculation that have less than `points_required` data points
        filtered_data = {
            pod: value for pod, value in data.items() if data_count.get(pod, 0) >= self.settings.points_required
        }

        if len(filtered_data) == 0:
            return ResourceRecommendation.undefined(info="Not enough data")

        if (
            object_data.hpa is not None
            and object_data.hpa.target_memory_utilization_percentage is not None
            and not self.settings.allow_hpa
        ):
            return ResourceRecommendation.undefined(
                info=held_by_hpa_info(object_data.hpa, "memory", object_data.hpa.target_memory_utilization_percentage)
            )

        actual_recomm_memory_usage, memory_usage_beffered = self.settings.calculate_memory_proposal(
            filtered_data, max_oomkill_value
        )

        # The request is derived from a gauge sampled every scrape interval, so it is blind to
        # peaks shorter than that gap. The limit must not inherit that blind spot: floor it at the
        # cgroup's own high-water mark, which cannot miss a peak. Limits are not reserved capacity
        # and do not enter the savings calculation, so this costs nothing and prevents OOMKills.
        high_water = self._max_usage_high_water(history_data, filtered_data.keys())
        memory_limit = memory_usage_beffered
        if high_water > 0:
            limit_floor = high_water * (1 + self.settings.memory_limit_buffer_percentage / 100)
            # The high-water mark counts reclaimable page cache, which grows to fill whatever limit
            # the container is given. Left uncapped, a cache-saturated container would ratchet its
            # own limit up by the buffer on every scan. A container that never breached its limit
            # and never OOMKilled has already proven it needs no more than it has.
            allocated_limit = object_data.allocations.limits.get(ResourceType.Memory)
            if (
                not oom_details["oomkill_detected"]
                and isinstance(allocated_limit, (int, float))
                and high_water <= allocated_limit
            ):
                limit_floor = min(limit_floor, float(allocated_limit))
            memory_limit = max(memory_limit, limit_floor)

        # Build config with detailed OOM information
        config = {
            "actual_recommended_request": actual_recomm_memory_usage,
            "actual_recommended_limit": actual_recomm_memory_usage,
            "memory_high_water_mark": high_water or None,
            "memory_sampling_gap_ratio": (
                round(high_water / actual_recomm_memory_usage, 3)
                if high_water > 0 and actual_recomm_memory_usage > 0
                else None
            ),
            **oom_details,  # Include all OOM details
        }

        return ResourceRecommendation(request=memory_usage_beffered, limit=memory_limit, config=config)

    @staticmethod
    def _max_usage_high_water(history_data: MetricsPodData, pods) -> float:
        """Peak of the cgroup memory high-water mark across the pods used for the recommendation.

        Returns 0 when the metric is unavailable (older cAdvisor / cgroup versions), which leaves
        the limit equal to the request - the behaviour before this loader existed.
        """
        data = history_data.get("MaxUsageMemoryLoader", {})
        # Prometheus serialises a gap as the string "NaN", so a single missed scrape can put a
        # NaN in a pod's samples. np.max would propagate it and then max() over the per-pod
        # results is order-dependent with NaN - one unlucky pod ordering silently drops the
        # floor this method exists to provide. Ignore NaN samples, and pods that have only NaN.
        values = [
            float(np.nanmax(v[:, 1]))
            for pod, v in data.items()
            if pod in pods and len(v) > 0 and not np.isnan(v[:, 1]).all()
        ]
        return max(values) if values else 0.0

    def run(self, history_data: MetricsPodData, object_data: K8sObjectData) -> RunResult:
        result = {
            ResourceType.CPU: self.__calculate_cpu_proposal(history_data, object_data),
            ResourceType.Memory: self.__calculate_memory_proposal(history_data, object_data),
        }
        return result
