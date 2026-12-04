FROM alpine:3.20
ARG CN_MIRROR=1
RUN if [ "$CN_MIRROR" = "1" ]; then \
      sed -i 's/dl-cdn.alpinelinux.org/mirrors.tuna.tsinghua.edu.cn/g' /etc/apk/repositories; \
      PIP_ARGS="-i https://pypi.tuna.tsinghua.edu.cn/simple"; \
    fi \
    && apk add --no-cache python3 py3-pip py3-cryptography wget \
    && pip3 install --break-system-packages --no-cache-dir $PIP_ARGS fastapi uvicorn pyjwt
WORKDIR /app
COPY . .
EXPOSE 8080
CMD ["uvicorn", "main:app", "--host", "0.0.0.0", "--port", "8080", "--timeout-graceful-shutdown", "25"]
