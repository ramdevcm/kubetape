apiVersion: apps/v1
kind: Deployment
metadata: {name: data, namespace: bench, labels: {app: data}}
spec:
  replicas: 2
  selector: {matchLabels: {app: data}}
  template:
    metadata: {labels: {app: data}}
    spec:
      containers:
        - name: app
          image: ${APP_IMAGE}
          command: ["python", "/app/server.py"]
          env:
            - {name: SVC, value: data}
            - {name: UPSTREAM, value: ""}
          ports: [{containerPort: 8080}]
          readinessProbe:
            httpGet: {path: /healthz, port: 8080}
            periodSeconds: 2
          volumeMounts: [{name: code, mountPath: /app}]
      volumes:
        - name: code
          configMap: {name: bench-app}
---
apiVersion: v1
kind: Service
metadata: {name: data, namespace: bench}
spec:
  selector: {app: data}
  ports: [{port: 8080, targetPort: 8080}]
---
apiVersion: apps/v1
kind: Deployment
metadata: {name: api, namespace: bench, labels: {app: api}}
spec:
  replicas: 2
  selector: {matchLabels: {app: api}}
  template:
    metadata: {labels: {app: api}}
    spec:
      containers:
        - name: app
          image: ${APP_IMAGE}
          command: ["python", "/app/server.py"]
          env:
            - {name: SVC, value: api}
            - {name: UPSTREAM, value: "data.bench.svc:8080"}
          ports: [{containerPort: 8080}]
          readinessProbe:
            httpGet: {path: /healthz, port: 8080}
            periodSeconds: 2
          volumeMounts: [{name: code, mountPath: /app}]
      volumes:
        - name: code
          configMap: {name: bench-app}
---
apiVersion: v1
kind: Service
metadata: {name: api, namespace: bench}
spec:
  selector: {app: api}
  ports: [{port: 8080, targetPort: 8080}]
---
apiVersion: apps/v1
kind: Deployment
metadata: {name: web, namespace: bench, labels: {app: web}}
spec:
  replicas: 2
  selector: {matchLabels: {app: web}}
  template:
    metadata: {labels: {app: web}}
    spec:
      containers:
        - name: app
          image: ${APP_IMAGE}
          command: ["python", "/app/server.py"]
          env:
            - {name: SVC, value: web}
            - {name: UPSTREAM, value: "api.bench.svc:8080"}
          ports: [{containerPort: 8080}]
          readinessProbe:
            httpGet: {path: /healthz, port: 8080}
            periodSeconds: 2
          volumeMounts: [{name: code, mountPath: /app}]
      volumes:
        - name: code
          configMap: {name: bench-app}
---
apiVersion: v1
kind: Service
metadata: {name: web, namespace: bench}
spec:
  selector: {app: web}
  ports: [{port: 8080, targetPort: 8080}]
