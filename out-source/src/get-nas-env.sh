#!/bin/bash
# Run in Google Cloud Shell (same project as the Cloud Run billing):   bash get-nas-env.sh
# Makes billing.env for the NAS from the secrets Cloud Run already uses. Download it, then delete it here.
set -e
PROJECT=$(gcloud config get-value project 2>/dev/null)
[ -z "$PROJECT" ] && { echo "Run: gcloud config set project YOUR-PROJECT-ID  first"; exit 1; }
get() { gcloud secrets versions access latest --secret="$1"; }
if ! gcloud secrets describe mb-edge-key >/dev/null 2>&1; then
  echo "mb-edge-key is missing – run  bash deploy.sh  (Billing 1.29.0) first."; exit 1
fi
umask 077
{
  echo "MB_DRIVE_FOLDER=MUKUNDHA BILLING ONLINE"
  echo "MB_DRIVE_CLIENT_ID=$(get mb-drive-client-id)"
  echo "MB_DRIVE_CLIENT_SECRET=$(get mb-drive-secret)"
  echo "MB_DRIVE_REFRESH_TOKEN=$(get mb-drive-token)"
  echo "MB_SECRET_KEY=$(get mb-secret-key)"
  echo "MB_EDGE_KEY=$(get mb-edge-key)"
} > billing.env
echo
echo "billing.env is ready. Download it with:   cloudshell download billing.env"
echo "then remove it from Cloud Shell:          rm billing.env"
echo "Put it in /volume3/docker/billing on the NAS. It holds the Google Drive permission – do not share it."
