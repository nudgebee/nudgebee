import logging
from typing import Optional, Union

from controllers.base import BaseController
from handlers.spend_handler import process_spend
from metrics import otel_metrics
from utils.datetime_utils import utc_from_epoch_seconds

logger = logging.getLogger(__name__)


class OpenCostController(BaseController):
    # assuming account id for dev
    def __init__(self):
        super().__init__()
        self.account: Optional[str] = None
        self.tenant: Optional[str] = None
        self.data: Optional[dict] = None
        self.start_date: Union[int, float, None] = None
        self.end_date: Union[int, float, None] = None

    @staticmethod
    def validate_parameters(**kwargs):
        pass

    def store_data(self, metric_data: dict, start_date: float, end_date: float, account_id: str, tenant: str) -> None:
        self.data = metric_data
        self.start_date = start_date
        self.end_date = end_date
        self.account = account_id
        self.tenant = tenant
        # Spend posted here is processed inline, not via the spend queue, so it is
        # instrumented here; the last-synced write below is not handler work.
        with otel_metrics.track_handler("spend", tenant, account_id, "opencost"):
            process_spend(self.data, self.tenant, self.account)
        self.update_agent_last_synced_in_db(account_id=account_id, new_date=utc_from_epoch_seconds(self.end_date))
