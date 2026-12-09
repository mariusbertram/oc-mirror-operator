# Verify external action references reachable from release workflows.
require "yaml"
require "set"

pending = Dir[".github/workflows/*release*.{yml,yaml}"]
abort "No release workflows found" if pending.empty?
checked = Set.new
until pending.empty?
  path = pending.pop
  next unless checked.add?(File.expand_path(path))
  document = YAML.safe_load(File.read(path), aliases: true)
  jobs = document.fetch("jobs", {}).values
  steps = jobs + jobs.flat_map { |job| job.fetch("steps", []) } +
    document.fetch("runs", {}).fetch("steps", [])
  steps.each do |step|
    ref = step["uses"]
    next unless ref
    if ref.start_with?("./")
      nested = File.directory?(ref) ? Dir[File.join(ref, "action.{yml,yaml}")].first : ref
      abort "#{path}: missing local action #{ref}" unless nested && File.file?(nested)
      pending << nested
    elsif !ref.match?(/@[0-9a-f]{40}\z/)
      abort "#{path}: pin #{ref} to a full commit SHA"
    end
  end
end
puts "Verified release action pins in #{checked.size} files"
