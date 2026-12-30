apiVersion: batch/v1
kind: Job
metadata: {name: ${JOB}, namespace: bench}
spec:
  backoffLimit: 0
  ttlSecondsAfterFinished: 600
  template:
    spec:
      restartPolicy: Never
      containers:
        - name: k6
          image: ${K6_IMAGE}
          args: ["run", "--quiet", "/scripts/load.js"]
          env:
            - {name: RATE, value: "${RATE}"}
            - {name: DURATION, value: "${RUN_DURATION}"}
          volumeMounts: [{name: scripts, mountPath: /scripts}]
      volumes:
        - name: scripts
          configMap: {name: bench-k6}
