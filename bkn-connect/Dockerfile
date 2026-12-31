# Copyright openbkn.ai
#
# Licensed under the OpenBKN License. See LICENSE-OPENBKN.txt in the project root.

# docker build bkn-connect
FROM python:3.12-slim

ARG PIP_INDEX_URL=https://pypi.org/simple
WORKDIR /opt/bkn-connect

COPY requirements.lock .
RUN pip install --no-cache-dir --require-hashes -i ${PIP_INDEX_URL} -r requirements.lock

COPY app ./app

RUN groupadd -g 1001 bkn && useradd -u 1001 -g bkn -M -s /usr/sbin/nologin bkn
USER 1001
ENV PYTHONUNBUFFERED=1

EXPOSE 8080
CMD ["python", "-m", "app.main"]
