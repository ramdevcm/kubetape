FROM eclipse-temurin:21-jdk AS build
COPY Svc.java /src/Svc.java
RUN javac -d /out /src/Svc.java
FROM eclipse-temurin:21-jre
COPY --from=build /out /app
USER 1000:1000
ENTRYPOINT ["java", "-cp", "/app", "Svc"]
