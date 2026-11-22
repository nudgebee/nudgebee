from flask import request
import json
from apis.base.api import BaseAuthApi, read_json_body
from config import Configs
from handlers.account_status import drop_if_disabled
from controllers.event_controller import EventController


class Events(BaseAuthApi):
    def __init__(self, api=None, *args, **kwargs):
        super().__init__(api, *args, **kwargs)

    def _get_controller_class(self):
        return EventController

    def post(self):
        cloud_account_id = request.cloud_account_id
        tenant = request.tenant
        # Checked before the body is read: a disabled account's upload is never
        # parsed or published. 200, not 4xx -- see handlers/account_status.py.
        if not drop_if_disabled(Configs.RABBIT_MQ_EVENT_QUEUE, cloud_account_id, tenant, "intake"):
            event_data = read_json_body()
            self.controller.post_async(tenant, cloud_account_id, event_data)
        return json.dumps({"success": True}), 200, {"ContentType": "application/json"}
