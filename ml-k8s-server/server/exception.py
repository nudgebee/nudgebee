class CancelPrediction(Exception):
    pass


class MetricsReadError(ValueError):
    """The metrics could not be read, as opposed to there being none."""
