"""Create compute and a notebook job, run it, collect task output, then terminate compute."""

from databricks.sdk import WorkspaceClient
from databricks.sdk.service import jobs

workspace = WorkspaceClient(profile="<profile>")
clusters = list(workspace.clusters.list())
created = workspace.clusters.create_and_wait(
    cluster_name="<cluster name>",
    spark_version=workspace.clusters.select_spark_version(latest=True, long_term_support=True),
    node_type_id=workspace.clusters.select_node_type(local_disk=True, min_memory_gb=16),
    num_workers=1,
    autotermination_minutes=30,
)
cluster_id = created.cluster_id
workspace.clusters.ensure_cluster_is_running(cluster_id)

job = workspace.jobs.create(
    name="<job name>",
    tasks=[
        jobs.Task(
            task_key="notebook",
            existing_cluster_id=cluster_id,
            notebook_task=jobs.NotebookTask(notebook_path="/Workspace/<notebook path>"),
        )
    ],
)
completed = workspace.jobs.run_now_and_wait(job_id=job.job_id)
result_state = completed.state.result_state if completed.state else None
outputs = {
    task.task_key: workspace.jobs.get_run_output(run_id=task.run_id)
    for task in completed.tasks or []
    if task.run_id is not None
}
workspace.clusters.delete(cluster_id=cluster_id)
# Termination is not permanent deletion. The job definition remains in the workspace.
