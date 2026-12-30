import logging
from unittest.mock import MagicMock

import pytest

from server.recommendation.cluster_rightsizing_recommendation import (
    ClusterRightSizingRecommendation,
    InstanceMeta,
)


def _recommendation():
    recommendation = ClusterRightSizingRecommendation.__new__(ClusterRightSizingRecommendation)
    recommendation.account_id = "acct-1"
    return recommendation


def _instance(instance_type, cost):
    return InstanceMeta("gcp", "us-central1", instance_type, 8, 32, cost, None)


def _node(flavor):
    return {"node_flavor": flavor, "node_region": "us-central1", "memory_capacity": "32768", "cpu_capacity": "8"}


def test_each_node_is_priced_at_the_cheapest_price_of_its_type():
    instances = [_instance("n2d-standard-8", 0.40), _instance("n2d-standard-8", 0.34), _instance("e2-standard-8", 0.27)]

    cost, _ = _recommendation()._price_current_nodes(
        [_node("n2d-standard-8"), _node("n2d-standard-8"), _node("e2-standard-8")], instances
    )

    assert cost == pytest.approx(0.34 + 0.34 + 0.27)


def test_no_current_cost_is_reported_when_a_node_has_no_price(caplog):
    with caplog.at_level(logging.WARNING):
        cost, _ = _recommendation()._price_current_nodes(
            [_node("n2d-standard-8"), _node("c3-standard-8")], [_instance("n2d-standard-8", 0.34)]
        )

    assert cost == 0
    assert "1 of 2 nodes" in caplog.text
    assert "c3-standard-8" in caplog.text


def test_only_on_demand_prices_are_loaded():
    recommendation = _recommendation()
    conn = recommendation.engine = MagicMock()
    execute = conn.connect.return_value.__enter__.return_value.execute
    execute.return_value.fetchall.return_value = []

    recommendation.load_pricing_data("gcp", "us-central1")

    assert "pricing_model = 'on_demand'" in str(execute.call_args.args[0])
