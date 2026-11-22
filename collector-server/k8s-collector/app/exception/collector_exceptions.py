from werkzeug.exceptions import HTTPException


class UnauthorizedError(HTTPException):
    code = 401
    name = "Unauthorized"


class InvalidTokenError(HTTPException):
    code = 403
    name = "InvalidTokenError"


class BadRequestError(HTTPException):
    code = 400
    name = "BadRequestError"


class InternalServerError(HTTPException):
    code = 500
    name = "InternalServerError"


class ServiceUnavailableError(HTTPException):
    code = 503
    name = "ServiceUnavailableError"


class PayloadTooLargeError(HTTPException):
    code = 413
    name = "PayloadTooLargeError"
