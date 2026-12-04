ARG WORKSPACE_BASE_IMAGE=later-bender-workspace:local
FROM ${WORKSPACE_BASE_IMAGE}

WORKDIR /opt/lb-code-mode
COPY code_mode/package*.json ./
RUN npm ci --omit=dev --ignore-scripts
COPY code_mode/evaluator.mjs code_mode/worker.mjs ./
WORKDIR /workspace
