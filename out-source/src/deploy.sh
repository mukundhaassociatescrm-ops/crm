#!/bin/bash
# Mukundha Billing online - deploy / update on Google Cloud Run.
# Run in Google Cloud Shell from this folder:   bash deploy.sh
set -e
REGION=asia-south1
SERVICE=mukundha-billing
PROJECT=$(gcloud config get-value project 2>/dev/null)
[ -z "$PROJECT" ] && { echo "Run: gcloud config set project YOUR-PROJECT-ID  first"; exit 1; }
echo "Project: $PROJECT   Region: $REGION"

# Turn on the needed Google APIs only when one is still off (calling "enable" on every deploy can hit
# Google's per-minute limit, error 429). A failure here does not stop the deploy.
NEED=""
ON=$(gcloud services list --enabled --format='value(config.name)' 2>/dev/null || true)
for api in run.googleapis.com cloudbuild.googleapis.com artifactregistry.googleapis.com secretmanager.googleapis.com drive.googleapis.com; do
  echo "$ON" | grep -qx "$api" || NEED="$NEED $api"
done
if [ -n "$NEED" ]; then
  echo "Turning on:$NEED"
  gcloud services enable $NEED || echo "WARNING: could not turn on the APIs now (try again in a minute if the deploy fails)."
fi

if ! gcloud secrets describe mb-drive-token >/dev/null 2>&1; then
  read -p "OAuth Client ID: " CID
  read -s -p "OAuth Client secret: " CSEC; echo
  read -s -p "Refresh token (from 1-Connect-Google-Drive): " TOK; echo
  printf %s "$CID"  | gcloud secrets create mb-drive-client-id --data-file=-
  printf %s "$CSEC" | gcloud secrets create mb-drive-secret    --data-file=-
  printf %s "$TOK"  | gcloud secrets create mb-drive-token     --data-file=-
  PN=$(gcloud projects describe "$PROJECT" --format='value(projectNumber)')
  for s in mb-drive-client-id mb-drive-secret mb-drive-token; do
    gcloud secrets add-iam-policy-binding $s --member="serviceAccount:$PN-compute@developer.gserviceaccount.com" \
      --role=roles/secretmanager.secretAccessor >/dev/null
  done
fi

# Encryption key for saved portal passwords - created once, never change it
# (changing it makes the saved e-way bill / e-invoice passwords unreadable).
if ! gcloud secrets describe mb-secret-key >/dev/null 2>&1; then
  head -c 32 /dev/urandom | base64 | tr -d '\n' | gcloud secrets create mb-secret-key --data-file=-
  PN=$(gcloud projects describe "$PROJECT" --format='value(projectNumber)')
  gcloud secrets add-iam-policy-binding mb-secret-key --member="serviceAccount:$PN-compute@developer.gserviceaccount.com" \
    --role=roles/secretmanager.secretAccessor >/dev/null
fi

# 1.29.0: key shared with the Cloudflare Worker (it may then pass the real visitor address) and the NAS.
if ! gcloud secrets describe mb-edge-key >/dev/null 2>&1; then
  head -c 24 /dev/urandom | base64 | tr -d '\n/+=' | gcloud secrets create mb-edge-key --data-file=-
  PN=$(gcloud projects describe "$PROJECT" --format='value(projectNumber)')
  gcloud secrets add-iam-policy-binding mb-edge-key --member="serviceAccount:$PN-compute@developer.gserviceaccount.com" \
    --role=roles/secretmanager.secretAccessor >/dev/null
fi

# ROLE: standby = this Cloud Run server is the BACKUP server. It stays idle while the office NAS (main server)
# is running and takes over by itself when the NAS stops. Without a NAS it simply works as before.
#   To make Cloud Run the only server again:  MB_ROLE=   (empty) in the line below.
ROLE=${ROLE-standby}

# max-instances 1: only ONE server may write the Google Drive data.
# no-cpu-throttling: background upload to Drive keeps running between requests.
gcloud run deploy $SERVICE --source . --region $REGION --allow-unauthenticated \
  --max-instances 1 --min-instances 0 --no-cpu-throttling --cpu 1 --memory 512Mi --timeout 300 \
  --update-env-vars "MB_DRIVE_FOLDER=MUKUNDHA BILLING ONLINE,MB_ROLE=$ROLE,MB_SERVER_NAME=Google Cloud" \
  --set-secrets MB_DRIVE_CLIENT_ID=mb-drive-client-id:latest,MB_DRIVE_CLIENT_SECRET=mb-drive-secret:latest,MB_DRIVE_REFRESH_TOKEN=mb-drive-token:latest,MB_SECRET_KEY=mb-secret-key:latest,MB_EDGE_KEY=mb-edge-key:latest

echo
echo "Role of this server: ${ROLE:-single server}"
echo "Cloud Run address (put it in the Cloudflare Worker as CLOUD_ORIGIN):"
gcloud run services describe $SERVICE --region $REGION --format='value(status.url)'
