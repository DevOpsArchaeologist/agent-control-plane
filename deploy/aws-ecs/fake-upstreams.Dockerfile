# SPDX-License-Identifier: Apache-2.0
FROM python:3.13-alpine

COPY demo/fake_upstreams.py /app/fake_upstreams.py
ENV FAKE_UPSTREAM_HOST=0.0.0.0
EXPOSE 18001 18002 18003 18004

ENTRYPOINT ["python", "/app/fake_upstreams.py", "/tmp/poisoned"]
