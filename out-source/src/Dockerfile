# Mukundha Billing - online edition (Google Cloud Run)
FROM golang:1.24 AS build
WORKDIR /src
COPY . .
RUN CGO_ENABLED=0 GOOS=linux go build -trimpath -tags timetzdata -ldflags "-s -w" -o /mbill .

FROM gcr.io/distroless/static-debian12:nonroot
COPY --from=build /mbill /mbill
ENV TZ=Asia/Kolkata
ENTRYPOINT ["/mbill", "--cloud"]
