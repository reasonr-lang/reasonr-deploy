"""Uploads files to the backups' bucket: upload.py <prefix> <file>…, each
as <prefix>/<its name>; latest <prefix> prints the newest key under it.
Run in the backups' image (boto3) with S3_ENDPOINT, BUCKET and the AWS
credentials."""
import os
import sys

import boto3

s3 = boto3.client("s3", endpoint_url=os.environ["S3_ENDPOINT"])
bucket = os.environ.get("BUCKET", "backups")
if sys.argv[1] == "latest":
    keys = [o["Key"] for p in s3.get_paginator("list_objects_v2").paginate(Bucket=bucket, Prefix=sys.argv[2] + "/")
            for o in p.get("Contents", [])]
    print(max(keys) if keys else "")
elif sys.argv[1] == "get":
    s3.download_file(bucket, sys.argv[2], sys.argv[3])
else:
    for f in sys.argv[2:]:
        s3.upload_file(f, bucket, f"{sys.argv[1]}/{os.path.basename(f)}")
        print(f"{sys.argv[1]}/{os.path.basename(f)}")
