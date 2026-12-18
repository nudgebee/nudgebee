import json
import uuid

from flask import request

from apis.base.api import BaseAuthApi
from exception.collector_exceptions import BadRequestError, NotFoundError
from controllers.task_controller import TaskController


class Task(BaseAuthApi):
    def __init__(self, api=None, *args, **kwargs):
        super().__init__(api, *args, **kwargs)

    def _get_controller_class(self):
        return TaskController

    def post(self, task_id: str):
        # agent_task.id is a uuid column: anything else failed in Postgres and answered 500.
        try:
            task_id = str(uuid.UUID(task_id))
        except ValueError:
            raise BadRequestError("Task id must be a UUID")
        data = request.get_json()
        # save_task_status reads data["success"]; the agent always sends it.
        if not isinstance(data, dict) or "success" not in data:
            raise BadRequestError("Task result must be a JSON object with a 'success' field")
        agent_id = request.agent_id
        cloud_account_id = request.cloud_account_id
        tenant = request.tenant
        if not self.controller.post(tenant, cloud_account_id, agent_id, task_id, data):
            raise NotFoundError("No such task for this agent")
        return json.dumps({"success": True}), 200, {"ContentType": "application/json"}

    def get(self):
        agent_id = request.agent_id
        cloud_account_id = request.cloud_account_id
        tenant = request.tenant
        tasks, rem_task_count = self.controller.get_agent_tasks(tenant, cloud_account_id, agent_id)
        body = {"data": tasks, "remaining_task_count": rem_task_count}

        lambda_headers = {
            "Content-Type": "application/json",
        }
        return (body, 200, lambda_headers)
