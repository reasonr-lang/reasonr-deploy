"""The backups' bucket (plan 0042 §8): versioned, locked for 30 days (a
stolen credential cannot delete a backup), the logical exports kept a year
and Vault's snapshots 30 days. Run in the backups' image (boto3) with
S3_ENDPOINT, BUCKET and the AWS credentials."""
import os

import boto3
from botocore.exceptions import ClientError

s3 = boto3.client("s3", endpoint_url=os.environ["S3_ENDPOINT"])
bucket = os.environ.get("BUCKET", "backups")
try:
    s3.head_bucket(Bucket=bucket)
except ClientError:
    s3.create_bucket(Bucket=bucket, ObjectLockEnabledForBucket=True)
s3.put_bucket_versioning(Bucket=bucket, VersioningConfiguration={"Status": "Enabled"})
s3.put_object_lock_configuration(Bucket=bucket, ObjectLockConfiguration={
    "ObjectLockEnabled": "Enabled", "Rule": {"DefaultRetention": {"Mode": "GOVERNANCE", "Days": 30}}})
s3.put_bucket_lifecycle_configuration(Bucket=bucket, LifecycleConfiguration={"Rules": [
    {"ID": "logical", "Status": "Enabled", "Filter": {"Prefix": "logical/"}, "Expiration": {"Days": 365},
     "NoncurrentVersionExpiration": {"NoncurrentDays": 30}},
    {"ID": "vault", "Status": "Enabled", "Filter": {"Prefix": "vault/"}, "Expiration": {"Days": 30},
     "NoncurrentVersionExpiration": {"NoncurrentDays": 30}},
]})
print(f"the bucket {bucket}: versioned, locked 30 days")
