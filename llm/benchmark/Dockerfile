FROM public.ecr.aws/docker/library/debian:trixie-slim AS python-base
LABEL org.nudgebee.image.authors="dev@nudgebee.com"

ARG TARGETARCH
ENV MINICONDA_VER=latest
ENV PYTHONDONTWRITEBYTECODE=1
ENV PYTHONUNBUFFERED=1
ENV PATH=/opt/conda/bin:$PATH

# Install necessary packages
RUN apt-get update && \
    apt-get upgrade -y && \
    apt-get install -y --no-install-recommends \
    bash \
    ca-certificates \
    curl \
    git && \
    rm -rf /var/lib/apt/lists/* && \
    if [ "$TARGETARCH" = "arm64" ]; then \
        curl -fsSL https://github.com/conda-forge/miniforge/releases/download/26.9.4-2/Miniforge3-Linux-aarch64.sh -o miniforge.sh; \
    else \
        curl -fsSL https://github.com/conda-forge/miniforge/releases/download/26.9.4-2/Miniforge3-Linux-x86_64.sh -o miniforge.sh; \
    fi && \
    bash miniforge.sh -b -p /opt/conda && \
    rm miniforge.sh && \
    conda config --set channel_priority strict && \
    conda clean --yes --all

# Install kubectl
RUN curl -LO "https://dl.k8s.io/release/$(curl -L -s https://dl.k8s.io/release/stable.txt)/bin/linux/${TARGETARCH}/kubectl" && \
    chmod +x kubectl && \
    mv kubectl /usr/local/bin/

# Install helm (pinned): the helm-drift nubi fixtures install a release in before_test
RUN curl -fsSL "https://get.helm.sh/helm-v4.3.2-linux-${TARGETARCH}.tar.gz" | tar -xz -C /tmp && \
    mv /tmp/linux-${TARGETARCH}/helm /usr/local/bin/helm && \
    rm -rf /tmp/linux-${TARGETARCH} && \
    helm version --short

# ----- Stage: uv-base (installs python3 + uv) -----
FROM python-base AS uv-base

# Create a Conda environment
ENV PATH=/opt/conda/bin:$PATH
RUN conda update -n base -c defaults conda && \
    conda create -n myenv python=3.13 -y && \
    conda install -n myenv -c conda-forge pulp -y && \
    conda clean --yes --all

ENV PATH=/opt/conda/envs/myenv/bin:$PATH
WORKDIR /app

# Install uv (single fast binary)
RUN --mount=type=cache,target=/root/.cache/pip \
    pip install uv

COPY uv.lock pyproject.toml ./

# Install the exact versions from uv.lock (native `uv lock` format), then the
# project itself without re-resolving. `uv export --frozen` fails if the lock
# is out of date with pyproject.toml, and installing locked versions — instead
# of re-resolving pyproject's constraints — keeps the image reproducible and
# matches the tested dependency set (e.g. langchain-community==0.4.1 for ragas
# 0.4.3; a looser resolve pulled a langchain-community without
# `chat_models.vertexai`, breaking the ragas controller import).
RUN --mount=type=cache,target=/root/.cache/uv \
    --mount=type=cache,target=/root/.cache/pip \
    uv export --frozen --no-emit-project -o /tmp/requirements.txt && \
    uv pip install --system -r /tmp/requirements.txt && \
    uv pip install -e . --no-deps --system


# `production` image used for runtime
FROM uv-base AS production

# Copy conda environment from builder
COPY --from=uv-base /opt/conda /opt/conda
ENV PATH=/opt/conda/envs/myenv/bin:$PATH

WORKDIR /app
ENV PYTHONPATH /app
COPY benchmark_server /app/benchmark_server
COPY llm /app/llm
# Scenarios + pipeline driver for the event_code_fix agent (llm/agents/event_code_fix).
# git: its fix verification clones the fixture repo.
COPY event_code_fix /app/event_code_fix
COPY pyproject.toml /app/
COPY app.py /app/

# Set environment variables
ENV LOGGING_CONFIG_FILE=/app/benchmark_server/config/logging.json
ENV BENCHMARK_PORT=9999
# Default uvicorn worker count. Override in the deployment env if needed.
ENV UVICORN_WORKERS=1
# --proxy-headers + --forwarded-allow-ips so request.client.host reflects
# the real client (used by future per-IP rate-limiting / audit logging),
# and request.url.scheme reflects the X-Forwarded-Proto from the
# TLS-terminating ingress.
ENV UVICORN_PROXY_FLAGS="--proxy-headers --forwarded-allow-ips=*"
EXPOSE ${BENCHMARK_PORT}

# Dashboard is served by FastAPI at / (no separate Streamlit process needed)
CMD ["sh", "-c", "\
    conda run --no-capture-output -n myenv uvicorn --workers ${UVICORN_WORKERS} \
        ${UVICORN_PROXY_FLAGS} \
        --host 0.0.0.0 --port ${BENCHMARK_PORT} app:app --log-config ${LOGGING_CONFIG_FILE}"]
