// What a customer reads beside an image with the NVIDIA driver inside, where one is picked for a server.
const LICENCE = "https://www.nvidia.com/en-us/drivers/nvidia-license/"

export function DriverImageNote({ gpu }: { gpu: boolean | undefined }) {
  return (
    <p className="text-xs text-muted-foreground" data-testid="driver-image-note">
      The NVIDIA driver, Docker and the NVIDIA Container Toolkit are inside. The driver is NVIDIA's software, under{" "}
      <a className="underline underline-offset-4" href={LICENCE} target="_blank" rel="noreferrer">NVIDIA's licence</a>.
      {gpu === false ? " This server has no GPU, so the driver has nothing to do." : ""}
    </p>
  )
}
